package laravel

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// TestAptUpdateRetries runs apt_update against a fake apt-get that fails a
// set number of times, as a repository caught mid-sync does.
func TestAptUpdateRetries(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	cases := []struct {
		fails     int
		wantStale string
		wantTries int
	}{
		{0, "", 1},
		{1, "", 2},
		{3, "", 4},
		{99, "1", 4}, // never recovers: carry on with the old lists
	}
	for _, c := range cases {
		script := "set -euo pipefail\n" +
			"sleep() { :; }\n" +
			"N=0\n" +
			"apt-get() { N=$((N + 1)); [ \"$N\" -gt " + strconv.Itoa(c.fails) + " ]; }\n" +
			// The apt.conf.d write needs root; skip it here.
			strings.Replace(aptRetries, "[ -d /etc/apt/apt.conf.d ]", "false", 1) +
			"apt_update\n" +
			"echo \"tries=$N stale=$APT_LISTS_STALE\"\n"
		out, err := exec.Command("bash", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("fails=%d: apt_update failed the script: %v\n%s", c.fails, err, out)
		}
		want := "tries=" + strconv.Itoa(c.wantTries) + " stale=" + c.wantStale
		if !strings.Contains(string(out), want) {
			t.Errorf("fails=%d: want %q in output:\n%s", c.fails, want, out)
		}
		if gotWarn := strings.Contains(string(out), "Warning:"); gotWarn != (c.wantStale != "") {
			t.Errorf("fails=%d: warning shown = %v:\n%s", c.fails, gotWarn, out)
		}
	}
}
