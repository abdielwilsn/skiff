package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"skiff/internal/github"
	"skiff/internal/laravel"
	"skiff/internal/store"
)

// detectFramework answers the New site form's question "what is this
// repository?" by reading its top-level files on GitHub.
func (s *Server) detectFramework(w http.ResponseWriter, r *http.Request, _ store.Session) {
	repo := normalizeRepo(r.URL.Query().Get("repo"))
	branch := strings.TrimSpace(r.URL.Query().Get("branch"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	out := struct {
		Framework string `json:"framework,omitempty"`
		Name      string `json:"name,omitempty"`
	}{}
	if validRepo(repo) && validBranch(branch) && !s.cfg.DryRun {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		token := s.githubToken()
		if files, err := github.RootFiles(ctx, token, repo, branch); err == nil {
			read := func(name string) string {
				t, _ := github.FileText(ctx, token, repo, branch, name)
				return t
			}
			if id := laravel.DetectFramework(files, read); id != "" {
				out.Framework, out.Name = id, laravel.FrameworkByID(id).Name
			}
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}
