package jobs

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Steps: every log line that starts with "==> " begins a step of the job
// ("Fetching …", "Running deploy script"). The runner notes when each one
// started in job-N.steps next to the log, so the job page can show a
// timeline with how long each step took.

// Step is one step of a job.
type Step struct {
	Title string
	At    time.Time
}

func (r *Runner) stepsPath(id int64) string {
	return filepath.Join(r.logDir, fmt.Sprintf("job-%d.steps", id))
}

// stepWriter passes a job's output to its log and records step starts.
type stepWriter struct {
	log   io.Writer
	steps io.Writer
	line  []byte
	now   func() time.Time
}

func (s *stepWriter) Write(p []byte) (int, error) {
	n, err := s.log.Write(p)
	for _, b := range p[:n] {
		if b != '\n' {
			if len(s.line) < 300 {
				s.line = append(s.line, b)
			}
			continue
		}
		if title, ok := bytes.CutPrefix(bytes.TrimRight(s.line, "\r"), []byte("==> ")); ok && len(bytes.TrimSpace(title)) > 0 {
			fmt.Fprintf(s.steps, "%d\t%s\n", s.now().UnixMilli(), strings.ReplaceAll(string(bytes.TrimSpace(title)), "\t", " "))
		}
		s.line = s.line[:0]
	}
	return n, err
}

// Steps returns the steps a job has started so far, in order.
func (r *Runner) Steps(id int64) []Step {
	f, err := os.Open(r.stepsPath(id))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Step
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		ms, title, ok := strings.Cut(sc.Text(), "\t")
		n, err := strconv.ParseInt(ms, 10, 64)
		if !ok || err != nil {
			continue
		}
		out = append(out, Step{Title: title, At: time.UnixMilli(n)})
	}
	return out
}
