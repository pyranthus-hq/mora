package schedule

import (
	"bytes"
	"strings"
	"testing"

	"github.com/pyranthus-hq/mora/internal/config"
)

func TestUpdateDailyDoesNotRunAtLoad(t *testing.T) {
	if RunAtLoad("update-daily") {
		t.Error("update-daily must not run at install or login: it can replace the app under a running command")
	}
	if !RunAtLoad("index-hourly") {
		t.Error("index-hourly is an idempotent refresh and must keep RunAtLoad")
	}
	plist, ok := PlistFor(config.Config{StateDir: t.TempDir()}, "update-daily")
	if !ok {
		t.Fatal("update-daily must be a known job")
	}
	if strings.Contains(plist, "<key>RunAtLoad</key>") {
		t.Errorf("update-daily plist must not set RunAtLoad:\n%s", plist)
	}
	if !strings.Contains(plist, "<key>Hour</key><integer>4</integer>") {
		t.Errorf("update-daily plist must keep its 04:00 schedule:\n%s", plist)
	}
}

// Linux and WSL have no scheduler integration, so the printed line IS the
// install. It must carry the job's own cadence and the job's own command.
func TestInstallPrintsJobCronLineOnLinuxAndWSL(t *testing.T) {
	cron := map[string]string{
		"index-hourly": "0 * * * *", "ingest-hourly": "0 * * * *",
		"pulse-daily": "0 8 * * *", "doctor-pulse": "0 9 * * *",
		"backup-daily": "0 2 * * *", "git-daily": "0 3 * * *",
		"update-daily": "0 4 * * *", "lint-weekly": "0 9 * * 0",
	}
	t.Setenv("MORA_CONFIG_DIR", "/scratch/mora")
	origWSL, origGOOS, origExe := isWSL, runtimeGOOS, executable
	t.Cleanup(func() { isWSL, runtimeGOOS, executable = origWSL, origGOOS, origExe })
	seams := Seams{
		GOOS:       func() string { return "linux" },
		Executable: func() (string, error) { return "/opt/mora", nil },
	}
	for platform, wsl := range map[string]bool{"Linux": false, "WSL": true} {
		isWSL = func() bool { return wsl }
		for job, cmdArgs := range commands { // ranging commands makes a new job fail until it is listed here
			t.Run(platform+"/"+job, func(t *testing.T) {
				var out bytes.Buffer
				if err := Install(&out, config.Config{}, job, seams); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				if !strings.HasPrefix(got, platform) {
					t.Errorf("output should name %s:\n%s", platform, got)
				}
				if cron[job] == "" {
					t.Fatalf("no expected cron schedule for %s", job)
				}
				if want := "\n  " + cron[job] + " MORA_CONFIG_DIR=/scratch/mora /opt/mora " + cmdArgs + "\n"; !strings.Contains(got, want) {
					t.Errorf("missing cron line %q in:\n%s", want, got)
				}
				if want := "`mora " + cmdArgs + "`"; !strings.Contains(got, want) {
					t.Errorf("missing manual command %s in:\n%s", want, got)
				}
				if strings.Contains(got, "sync google") {
					t.Errorf("%s output must not point at Google sync:\n%s", job, got)
				}
			})
		}
	}
}
