package jobs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStepWriter(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{logDir: dir}
	sf, _ := os.Create(r.stepsPath(1))
	var log bytes.Buffer
	clock := time.UnixMilli(1000)
	w := &stepWriter{log: &log, steps: sf, now: func() time.Time { clock = clock.Add(time.Second); return clock }}
	// Steps can arrive split across writes, among other output.
	for _, chunk := range []string{"\n==> Fetch", "ing code\nCommit a1b2\n", "==> Running deploy script\r\n", "composer install\n  ==> not a step\n==> \n==> Done\n"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	sf.Close()
	if log.String() != "\n==> Fetching code\nCommit a1b2\n==> Running deploy script\r\ncomposer install\n  ==> not a step\n==> \n==> Done\n" {
		t.Errorf("log changed: %q", log.String())
	}
	steps := r.Steps(1)
	if len(steps) != 3 || steps[0].Title != "Fetching code" || steps[1].Title != "Running deploy script" || steps[2].Title != "Done" {
		t.Fatalf("steps = %+v", steps)
	}
	if !steps[1].At.After(steps[0].At) {
		t.Error("times out of order")
	}
	if r.Steps(2) != nil || filepath.Base(r.stepsPath(2)) != "job-2.steps" {
		t.Error("missing steps file should give no steps")
	}
}
