// Package report holds check results, reaches the verdict and renders it.
package report

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

type Status string

const (
	Pass          Status = "pass"
	Warn          Status = "warn"
	Fail          Status = "fail"
	Missing       Status = "missing"     // a required input was not supplied
	NotChecked    Status = "not-checked" // never counted as a pass
	NotApplicable Status = "not-applicable"
)

type Result struct {
	ID          string   `json:"id"`
	Component   string   `json:"component"`
	Title       string   `json:"title"`
	Status      Status   `json:"status"`
	Required    bool     `json:"required"`
	Measured    string   `json:"measured"`
	Requirement string   `json:"requirement"`
	Notes       []string `json:"notes,omitempty"`
	Fix         string   `json:"fix,omitempty"`
	// Values are the numbers this check was rated on. An accepted warning is
	// tied to the ones outside their limit.
	Values []Value `json:"values,omitempty"`
	// OtherCause is set when something besides those numbers is wrong too.
	OtherCause bool   `json:"-"`
	Downgraded bool   `json:"downgraded,omitempty"`
	AcceptedBy string `json:"acceptedBy,omitempty"`
	// AcceptWith is what an acceptance of exactly this result has to contain.
	AcceptWith string `json:"acceptWith,omitempty"`
	// FarTooSlow marks a speed far outside the recommendation, whether that
	// counts as a warning or a failure.
	FarTooSlow bool `json:"farTooSlow,omitempty"`
	// Blocks is true when this check alone keeps the verdict at not ready.
	Blocks     bool           `json:"blocks"`
	Thresholds map[string]any `json:"thresholds,omitempty"` // as used in this run
	Changed    []string       `json:"changedSettings,omitempty"`
}

type Value struct {
	Name    string  `json:"name"`
	Value   float64 `json:"value"`
	Outside bool    `json:"outsideLimit"`
}

type Component struct {
	Name    string         `json:"name"`
	Rating  string         `json:"rating"`
	Counts  map[Status]int `json:"counts"`
	Results []Result       `json:"results"`
}

// SchemaVersion goes up when a field of the JSON report is removed or changes
// meaning. New fields do not change it.
const SchemaVersion = 1

// Stage tells readers how settled the checker itself is. It does not depend on
// the version, so that an image people build themselves says it too. When the
// beta ends, remove it here, in the chart (Chart.yaml, NOTES.txt), in the
// Dockerfile, and in README.md, AGENTS.md and release/.
const (
	Stage      = "beta"
	BetaNotice = "This checker is in beta. Its checks and limits may still change. Go over the result with your contact at Materialize before you install."
)

type Report struct {
	Schema       int             `json:"schemaVersion"`
	Tool         string          `json:"tool"`
	Version      string          `json:"version"`
	Stage        string          `json:"stage"` // beta, until the checks and limits have settled
	RunID        string          `json:"runId"`
	RunName      string          `json:"runName,omitempty"` // the Kubernetes job, when there is one
	Mode         string          `json:"mode"`
	Started      time.Time       `json:"started"`
	Finished     time.Time       `json:"finished,omitzero"`
	Ready        bool            `json:"ready"`
	Verdict      string          `json:"verdict"`
	Blockers     []string        `json:"blockers"`
	FarTooSlow   []string        `json:"farTooSlow,omitempty"` // checks to review before installing
	InputsReady  bool            `json:"inputsReady"`
	Components   []Component     `json:"components"`
	Environment  []Fact          `json:"environment"`
	Changed      []config.Change `json:"changedSettings"`
	Interrupted  bool            `json:"interrupted,omitempty"`
	CleanupNotes []string        `json:"cleanupNotes,omitempty"`
}

type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Order is the order components appear in.
var Order = []string{
	"Install inputs", "Metadata database", "Object storage", "Kubernetes",
	"Nodes and capacity", "Local disk and swap", "Network, certificates and images", "People and operations",
}

func componentOf(id string) string {
	switch id[:strings.Index(id, "-")] {
	case "IN":
		return Order[0]
	case "DB":
		return Order[1]
	case "OS":
		return Order[2]
	case "K8":
		return Order[3]
	case "ND":
		return Order[4]
	case "SW":
		return Order[5]
	case "NW":
		return Order[6]
	}
	return Order[7]
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Finish applies policy to raw results, groups them and reaches the verdict.
func Finish(r *Report, c *config.Config, raw []Result) {
	r.Schema, r.Stage = SchemaVersion, Stage
	accepted := map[string][]config.AcceptedWarning{}
	for _, a := range c.Verdict.AcceptedWarnings {
		accepted[a.Check] = append(accepted[a.Check], a)
	}
	seen := map[string]bool{}
	for _, x := range raw {
		seen[x.ID] = true
	}
	for id := range c.Checks {
		if !seen[id] { // a check with no result must be visible
			raw = append(raw, Result{ID: id, Title: id, Status: NotChecked, Measured: "No result was produced"})
		}
	}
	by := map[string][]Result{}
	var fails, missing, unchecked, warns []string
	for _, x := range raw {
		ch := c.Checks[x.ID]
		x.Component, x.Required = componentOf(x.ID), ch.Required
		if !ch.Enabled {
			x.Status, x.Measured, x.Notes, x.Fix = NotChecked, "Turned off in the configuration", nil, ""
			x.FarTooSlow, x.Values, x.OtherCause = false, nil, false
		}
		onFail := ch.OnFail.Production
		if c.Mode == "evaluation" {
			onFail = ch.OnFail.Evaluation
		}
		if (x.Status == Fail || x.Status == Missing) && onFail == "warn" {
			x.Notes = append([]string{fmt.Sprintf("Would be %q, counted as a warning by the %s settings.", x.Status, c.Mode)}, x.Notes...)
			x.Status, x.Downgraded = Warn, true
		}
		if x.FarTooSlow {
			r.FarTooSlow = append(r.FarTooSlow, x.ID)
			x.Notes = append([]string{"Far slower than recommended. " + askFieldTeam}, x.Notes...)
		}
		if x.Status == Warn {
			accept(&x, accepted[x.ID])
		}
		if x.Required {
			switch x.Status {
			case Fail:
				fails = append(fails, x.ID)
			case Missing:
				missing = append(missing, x.ID)
			case NotChecked:
				unchecked = append(unchecked, x.ID)
			case Warn:
				if x.AcceptedBy == "" {
					warns = append(warns, x.ID)
				}
			case Pass, NotApplicable:
			default:
				panic("unknown status " + x.Status)
			}
		}
		if x.Status == Pass || x.Status == NotApplicable {
			x.Fix = ""
		}
		x.Blocks = x.Required && (x.Status == Fail ||
			x.Status == Missing && c.Verdict.MissingInputBlocks ||
			x.Status == NotChecked && c.Verdict.NotCheckedBlocks ||
			x.Status == Warn && c.Verdict.RequireWarningAcceptance && x.AcceptedBy == "")
		if ch.Thresholds.Kind != 0 {
			_ = ch.Thresholds.Decode(&x.Thresholds)
		}
		for _, d := range r.Changed {
			if strings.HasPrefix(d.Setting, "checks."+x.ID+".") {
				x.Changed = append(x.Changed, d.Setting)
			}
		}
		by[x.Component] = append(by[x.Component], x)
	}
	sortIDs(r.FarTooSlow)
	r.InputsReady = true
	for _, name := range Order {
		rs := by[name]
		sort.SliceStable(rs, func(i, j int) bool { return num(rs[i].ID) < num(rs[j].ID) })
		co := Component{Name: name, Counts: map[Status]int{}, Results: rs}
		for _, x := range rs {
			co.Counts[x.Status]++
			if name == Order[0] && x.Required && (x.Status == Missing || x.Status == Fail || x.Status == NotChecked) {
				r.InputsReady = false
			}
		}
		switch {
		case co.Counts[Fail] > 0:
			co.Rating = "Fail"
		case co.Counts[Missing] > 0 || co.Counts[NotChecked] > 0:
			co.Rating = "Incomplete"
		case co.Counts[Warn] > 0:
			co.Rating = "Pass with warnings"
		case co.Counts[Pass] == 0:
			co.Rating = "Not applicable"
		default:
			co.Rating = "Pass"
		}
		r.Components = append(r.Components, co)
	}
	r.Blockers = []string{}
	add := func(on bool, ids []string, one, many string) {
		if on && len(ids) > 0 {
			sortIDs(ids)
			r.Blockers = append(r.Blockers, plural(len(ids), one, many)+": "+strings.Join(ids, ", "))
		}
	}
	add(true, fails, "check failed", "checks failed")
	add(c.Verdict.MissingInputBlocks, missing, "required input is missing", "required inputs are missing")
	add(c.Verdict.NotCheckedBlocks, unchecked, "required check has no result", "required checks have no result")
	add(c.Verdict.RequireWarningAcceptance, warns, "warning has not been accepted by both sides", "warnings have not been accepted by both sides")
	if r.Interrupted {
		r.Blockers = append(r.Blockers, "The run was interrupted before it finished")
	}
	r.Ready = len(r.Blockers) == 0
	r.Verdict = "NOT READY"
	if r.Ready {
		r.Verdict = "READY"
	}
}

const askFieldTeam = "Have the field team at Materialize review this before you install."

// Review names the results that are far too slow, also when they only count as
// warnings or were accepted.
func (r *Report) Review() string {
	if len(r.FarTooSlow) == 0 {
		return ""
	}
	return "Far slower than recommended: " + strings.Join(r.FarTooSlow, ", ") + ". " + askFieldTeam
}

// Caveat says what a reader must know before trusting the verdict.
func (r *Report) Caveat() string {
	accepted := 0
	for _, c := range r.Components {
		for _, x := range c.Results {
			if x.AcceptedBy != "" {
				accepted++
			}
		}
	}
	var p []string
	if n := len(r.Changed); n > 0 {
		p = append(p, plural(n, "setting was changed from its default", "settings were changed from their defaults"))
	}
	if accepted > 0 {
		p = append(p, plural(accepted, "warning was accepted by name", "warnings were accepted by name"))
	}
	if len(p) == 0 {
		return ""
	}
	return "Based on configuration: " + strings.Join(p, ", and ") + ". See the details below."
}

func sortIDs(ids []string) {
	rank := func(id string) int {
		for i, n := range Order {
			if n == componentOf(id) {
				return i*1000 + num(id)
			}
		}
		return 0
	}
	sort.Slice(ids, func(i, j int) bool { return rank(ids[i]) < rank(ids[j]) })
}

func num(id string) (n int) {
	fmt.Sscanf(id[strings.Index(id, "-")+1:], "%d", &n)
	return
}

// Redactor removes known secret values from any text that leaves the tool.
type Redactor struct{ rep *strings.Replacer }

func NewRedactor(secrets ...string) *Redactor {
	set := map[string]bool{}
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) < 3 {
			continue
		}
		for _, v := range []string{s, url.QueryEscape(s), url.PathEscape(s), url.UserPassword("", s).String()[1:]} {
			set[v] = true
			j := fmt.Sprintf("%q", v)
			set[j[1:len(j)-1]] = true
		}
	}
	var all []string
	for s := range set {
		all = append(all, s)
	}
	sort.Slice(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	var pairs []string
	for _, s := range all {
		pairs = append(pairs, s, "[hidden]")
	}
	return &Redactor{strings.NewReplacer(pairs...)}
}

func (r *Redactor) Text(s string) string {
	if r == nil || r.rep == nil {
		return s
	}
	return r.rep.Replace(s)
}

// Clean redacts every free-text field of a report.
func (r *Redactor) Clean(rep *Report) {
	t := r.Text
	for i := range rep.Components {
		for j := range rep.Components[i].Results {
			x := &rep.Components[i].Results[j]
			x.Measured, x.Requirement, x.Fix, x.AcceptedBy = t(x.Measured), t(x.Requirement), t(x.Fix), t(x.AcceptedBy)
			for k := range x.Notes {
				x.Notes[k] = t(x.Notes[k])
			}
			for k, v := range x.Thresholds {
				if s, ok := v.(string); ok {
					x.Thresholds[k] = t(s)
				}
			}
		}
	}
	for i := range rep.Environment {
		rep.Environment[i].Value = t(rep.Environment[i].Value)
	}
	for i := range rep.CleanupNotes {
		rep.CleanupNotes[i] = t(rep.CleanupNotes[i])
	}
	for i := range rep.Changed {
		rep.Changed[i].Value = t(rep.Changed[i].Value)
	}
}
