package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"skiff/internal/github"
	"skiff/internal/laravel"
	"skiff/internal/notify"
	"skiff/internal/store"
)

// Pull request previews. With previews on, every pull request in the
// production site's repository (from a branch of that repository, not a
// fork: a fork's code would run on this server) gets its own environment at
// pr-<number>.<previews domain>, created when the pull request opens,
// deployed on every push to it, and deleted when it closes or merges. Each
// has its own database, Redis prefix and copy of production's .env, like
// staging; HTTPS if production has it; and production's password
// protection, if any. Skiff comments the link on the pull request.

// MaxPreviews bounds the previews running at once.
const MaxPreviews = 5

var hookEvents = map[bool][]string{false: {"push"}, true: {"push", "pull_request"}}

// setPreviews turns previews on (with the domain they go under) or off.
func (s *Server) setPreviews(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.siteURL(site) + "/environments#previews"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	if !site.IsProduction() {
		fail("Previews are set up on the production site.")
		return
	}
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.FormValue("domain"))), ".")
	on := r.FormValue("on") == "1"
	switch {
	case on && !site.AutoDeploy:
		fail("Turn on push to deploy (Settings → Git) first: previews use the same GitHub webhook.")
		return
	case on && (!validDomain(domain) || !strings.Contains(domain, ".")):
		fail("Enter the domain previews go under, like preview.example.com.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if site.HookID != 0 {
		if err := github.SetHookEvents(ctx, s.githubToken(), site.Repo, site.HookID, hookEvents[on]); err != nil {
			fail("Couldn't change the GitHub webhook: " + err.Error())
			return
		}
	}
	if !on {
		domain = ""
	}
	if err := s.st.SetSitePreviews(site.ID, domain); err != nil {
		s.serverError(w, err)
		return
	}
	if on {
		setFlash(w, "ok", "Previews are on. Pull request 42 will be at pr-42."+domain+".")
	} else {
		setFlash(w, "ok", "Previews are off. Open previews stay until you delete them.")
	}
	redirect(w, r, back)
}

// pullRequestEvent is the part of GitHub's pull_request payload Skiff uses.
type pullRequestEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Title string `json:"title"`
		Head  struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
}

// previewOf finds the preview environment of a pull request.
func (s *Server) previewOf(prod store.Site, number int) (store.Site, bool) {
	envs, err := s.st.Environments(prod)
	if err != nil {
		return store.Site{}, false
	}
	for _, e := range envs {
		if e.PreviewPR() == number {
			return e, true
		}
	}
	return store.Site{}, false
}

// handlePullRequest acts on a pull request delivery for prod's webhook and
// returns the reply for GitHub.
func (s *Server) handlePullRequest(prod store.Site, body []byte) (int, string) {
	if prod.Previews == "" || !prod.IsProduction() {
		return http.StatusOK, "ignored: previews are off"
	}
	var p pullRequestEvent
	if err := json.Unmarshal(body, &p); err != nil || p.Number <= 0 {
		return http.StatusBadRequest, "invalid JSON"
	}
	env, exists := s.previewOf(prod, p.Number)
	switch p.Action {
	case "closed":
		if !exists {
			return http.StatusOK, "no preview to remove"
		}
		if _, err := s.deletePreview(env); err != nil {
			return http.StatusInternalServerError, "couldn't remove the preview"
		}
		return http.StatusAccepted, "removing the preview"
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		return http.StatusOK, "ignored " + p.Action
	}
	if !strings.EqualFold(p.PullRequest.Head.Repo.FullName, prod.Repo) {
		return http.StatusOK, "ignored: pull requests from forks aren't previewed"
	}
	if !validBranch(p.PullRequest.Head.Ref) {
		return http.StatusOK, "ignored: unusual branch name"
	}
	sha := p.PullRequest.Head.SHA
	if len(sha) > 7 {
		sha = sha[:7]
	}
	if exists {
		if env.Status == store.SiteDeleting {
			return http.StatusConflict, "the preview is being removed"
		}
		if queued, _ := s.st.HasQueuedJob(env.ID, "deploy"); queued {
			return http.StatusOK, "a deploy is already queued"
		}
		if _, err := s.startDeploy(env, "pull request #"+fmt.Sprint(p.Number)+" "+sha); err != nil {
			return http.StatusInternalServerError, "couldn't queue the deploy"
		}
		return http.StatusAccepted, "deploying the preview"
	}
	// A new preview.
	if n := s.openPreviews(prod); n >= MaxPreviews {
		s.notify(notifyPreviewsFull(prod, p.Number))
		return http.StatusOK, fmt.Sprintf("not previewed: %d previews are already running", n)
	}
	name := fmt.Sprintf("pr-%d", p.Number)
	domain := name + "." + prod.Previews
	if msg := s.domainTaken(context.Background(), domain); msg != "" {
		return http.StatusConflict, msg
	}
	env, _, err := s.newEnvironment(prod, name, domain, p.PullRequest.Head.Ref, true, "pull request #"+fmt.Sprint(p.Number)+" "+sha)
	if err != nil {
		slog.Error("create preview", "site", prod.Domain, "pr", p.Number, "err", err)
		return http.StatusInternalServerError, "couldn't create the preview"
	}
	if prod.Protect != nil {
		_ = s.st.SetSiteProtect(env.ID, prod.Protect)
	}
	scheme := "http"
	if ok, _ := laravel.HTTPSEligible(domain); ok && prod.HTTPS {
		scheme = "https"
		s.queuePreviewHTTPS(env.ID)
	}
	link := scheme + "://" + domain
	if token := s.githubToken(); token != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			msg := fmt.Sprintf("🚢 **Preview:** %s\n\nDeployed by Skiff from `%s` on every push to this pull request, with its own database. It's removed when the pull request closes.", link, p.PullRequest.Head.Ref)
			if err := github.Comment(ctx, token, prod.Repo, p.Number, msg); err != nil {
				slog.Warn("comment preview link", "pr", p.Number, "err", err)
			}
		}()
	}
	return http.StatusAccepted, "creating the preview at " + link
}

// openPreviews counts a production site's previews.
func (s *Server) openPreviews(prod store.Site) int {
	envs, _ := s.st.Environments(prod)
	n := 0
	for _, e := range envs {
		if e.PreviewPR() > 0 {
			n++
		}
	}
	return n
}

// queuePreviewHTTPS gets a certificate for a new preview once its first
// deploy has run (jobs run in order).
func (s *Server) queuePreviewHTTPS(envID int64) {
	email, _ := s.st.Setting(keyACMEEmail)
	cur, _ := s.st.Site(envID)
	_, err := s.runner.Enqueue(&envID, "https", "Enable HTTPS for "+cur.Domain,
		func(ctx context.Context, log io.Writer) error {
			site, err := s.st.Site(envID)
			if err != nil {
				return err
			}
			if site.DeployedAt == nil {
				fmt.Fprintln(log, "The preview didn't deploy, so there's nothing to secure yet. Its next deploy tries again.")
				return nil
			}
			return s.deployer.EnableHTTPS(ctx, log, site, email)
		},
		func(err error) {
			if err != nil {
				return
			}
			if site, gerr := s.st.Site(envID); gerr == nil && site.DeployedAt != nil {
				_ = s.st.SetSiteHTTPS(envID, true)
			}
		})
	if err != nil {
		slog.Error("queue preview HTTPS", "err", err)
	}
}

// deletePreview removes a preview environment: its files, Nginx config,
// processes, certificate and its own database.
func (s *Server) deletePreview(env store.Site) (int64, error) {
	if env.PreviewPR() == 0 {
		return 0, errors.New("not a preview")
	}
	if err := s.st.SetSiteStatus(env.ID, store.SiteDeleting); err != nil {
		return 0, err
	}
	envID := env.ID
	return s.runner.Enqueue(&envID, "delete", "Delete preview "+env.Domain,
		func(ctx context.Context, log io.Writer) error {
			cur, err := s.st.Site(envID)
			if err != nil {
				return err
			}
			if err := s.deployer.Delete(ctx, log, cur); err != nil {
				return err
			}
			if db, err := s.st.DatabaseForSite(envID); err == nil {
				fmt.Fprintf(log, "\n==> Deleting the preview's database %s\n", db.Name)
				if err := s.deployer.DropDatabase(ctx, log, laravel.SpecOf(db)); err != nil {
					return err
				}
				_ = s.st.DeleteDatabase(db.ID)
			}
			return nil
		},
		func(err error) {
			if err != nil {
				_ = s.st.SetSiteStatus(envID, store.SiteFailed)
			} else {
				_ = s.st.DeleteSite(envID)
			}
		})
}

func notifyPreviewsFull(prod store.Site, number int) notify.Message {
	return notify.Message{Event: notify.EventJobFailed, Level: "warn",
		Title: fmt.Sprintf("No preview for pull request #%d of %s", number, prod.Repo),
		Body:  fmt.Sprintf("%d previews are already running, the most at once. Close or merge a pull request to make room.", MaxPreviews)}
}
