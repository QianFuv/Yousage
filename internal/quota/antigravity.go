package quota

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"yousage/internal/managedprocess"
)

const (
	// antigravityProbeLimit bounds `agy usage --json`, which refreshes the Google login over the network.
	antigravityProbeLimit = 30 * time.Second
	// antigravityStatusLimit bounds the optional `agy login --status` identity read.
	antigravityStatusLimit = 10 * time.Second
	// antigravityOutputLimit caps captured stdout from either command.
	antigravityOutputLimit = 256 * 1024
	// antigravityAutoUpdateVariable turns off agy's background self-updater only when set to exactly `true`.
	antigravityAutoUpdateVariable = "AGY_CLI_DISABLE_AUTO_UPDATE"
)

var (
	antigravitySignedIn    = regexp.MustCompile(`^Signed in as ([^\s@]+@[^\s@]+) \(Google OAuth\)\.$`)
	antigravityGeminiGroup = regexp.MustCompile(`(?i)^gemini(\s+models)?$`)
)

// antigravityWindows maps agy bucket windows to normalized kinds, labels and durations.
var antigravityWindows = map[string]struct {
	kind    string
	label   string
	minutes int
}{
	"5h":     {"session", "Session", 300},
	"weekly": {"weekly", "Weekly", 7 * 24 * 60},
}

// antigravityEnvironment disables agy's self-updater for probe runs.
//
// The updater runs detached from any console, and its `agy --version` check then opens a
// visible console window on Windows. A probe that only reads usage should not update agy.
// A nil environment inherits the current process environment, as managedprocess.Start does.
func antigravityEnvironment(environment []string) []string {
	if environment == nil {
		environment = os.Environ()
	}
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if key, _, _ := strings.Cut(entry, "="); !strings.EqualFold(key, antigravityAutoUpdateVariable) {
			result = append(result, entry)
		}
	}
	return append(result, antigravityAutoUpdateVariable+"=true")
}

// ProbeAntigravity reads limits with `agy usage --json` and the account email with `agy login --status`.
//
// Neither command starts a model turn. A missing executable is unsupported rather than a
// failed probe. The identity read is best effort: a failed credential check leaves the
// email empty instead of failing the limits.
func ProbeAntigravity(ctx context.Context, process managedprocess.Options, isEnabled bool) Account {
	checkedAt := checked(time.Now())
	account := Account{Limits: unavailable(checkedAt, "unsupported", "")}
	if !isEnabled || process.Executable == "" {
		return account
	}
	process.Environment = antigravityEnvironment(process.Environment)
	var email string
	var identity sync.WaitGroup
	identity.Go(func() {
		statusContext, cancel := context.WithTimeout(ctx, antigravityStatusLimit)
		defer cancel()
		status := process
		status.Arguments = []string{"login", "--status"}
		if output, err := managedprocess.Run(statusContext, status, nil, antigravityOutputLimit); err == nil {
			if match := antigravitySignedIn.FindStringSubmatch(strings.TrimSpace(string(output))); match != nil {
				email = match[1]
			}
		}
	})
	usageContext, cancel := context.WithTimeout(ctx, antigravityProbeLimit)
	defer cancel()
	usage := process
	usage.Arguments = []string{"usage", "--json"}
	output, err := managedprocess.Run(usageContext, usage, nil, antigravityOutputLimit)
	identity.Wait()
	account.Email = email
	if err != nil {
		message := "Antigravity could not read usage. Run `agy usage` to check the sign-in."
		if errors.Is(err, context.DeadlineExceeded) {
			message = "Antigravity usage probe timed out."
		} else if errors.Is(err, context.Canceled) {
			message = "Antigravity usage probe was cancelled."
		}
		account.Limits = unavailable(checkedAt, "probeFailed", message)
		return account
	}
	limits, err := MapAntigravity(output, checkedAt)
	if err != nil {
		account.Limits = unavailable(checkedAt, "probeFailed", err.Error())
		return account
	}
	account.Limits = limits
	return account
}

// MapAntigravity converts the Gemini group of the `agy usage --json` report into limit windows.
//
// Buckets of other model groups (Claude and GPT) are deliberately not shown.
func MapAntigravity(data []byte, checkedAt string) (Limits, error) {
	var report struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Id                string   `json:"id"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(data, &report) != nil || report.Status != "SUCCESS" || report.Command.Name != "usage" {
		return Limits{}, errors.New("Antigravity returned an invalid usage report.")
	}
	windows := []Window{}
	for _, group := range report.Command.Data.Groups {
		for _, bucket := range group.Buckets {
			mapped, isKnownWindow := antigravityWindows[bucket.Window]
			isGemini := antigravityGeminiGroup.MatchString(strings.TrimSpace(group.Name)) || strings.HasPrefix(bucket.Id, "gemini-")
			if !isGemini || !isKnownWindow || bucket.Id == "" || bucket.RemainingFraction == nil || math.IsNaN(*bucket.RemainingFraction) || math.IsInf(*bucket.RemainingFraction, 0) {
				continue
			}
			windows = append(windows, Window{Id: bucket.Id, Kind: mapped.kind, Label: mapped.label, UsedPercent: percent((1 - *bucket.RemainingFraction) * 100), ResetsAt: iso(bucket.ResetTime), WindowDurationMins: duration(mapped.minutes)})
		}
	}
	if len(windows) == 0 {
		return Limits{}, errors.New("Antigravity did not return usable Gemini quota information.")
	}
	return makeLimits(checkedAt, windows), nil
}
