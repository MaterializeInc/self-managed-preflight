package report

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"strings"
	"time"
)

var labels = map[Status]string{
	Pass: "PASS", Warn: "WARN", Fail: "FAIL", Missing: "MISSING", NotChecked: "NOT CHECKED", NotApplicable: "N/A",
}

func (r *Report) JSON() ([]byte, error) { return json.MarshalIndent(r, "", "  ") }

// Text writes the report for a terminal or a job log.
func (r *Report) Text(w io.Writer) {
	line := strings.Repeat("=", 78)
	fmt.Fprintf(w, "\n%s\nMaterialize preflight (%s): %s   (%s rules, run %s)\n%s\n%s\n\n", line, Stage, r.Verdict, r.Mode, r.RunID, line, BetaNotice)
	for _, b := range r.Blockers {
		fmt.Fprintf(w, "  - %s\n", b)
	}
	if s := r.Review(); s != "" {
		fmt.Fprintf(w, "\n  !! %s\n\n", s)
	}
	if s := r.Caveat(); s != "" {
		fmt.Fprintf(w, "%s\n", s)
	}
	if len(r.Components) == 0 {
		return // not finished yet
	}
	fmt.Fprintf(w, "\n%-36s %s\n", "COMPONENT", "RATING")
	for _, c := range r.Components {
		fmt.Fprintf(w, "%-36s %-20s %s\n", c.Name, c.Rating, c.Summary())
	}
	fmt.Fprintf(w, "\nEnvironment\n")
	for _, f := range r.Environment {
		fmt.Fprintf(w, "  %s: %s\n", f.Name, f.Value)
	}
	for _, c := range r.Components {
		fmt.Fprintf(w, "\n%s: %s\n", c.Name, c.Rating)
		for _, x := range c.Results {
			fmt.Fprintf(w, "  %-11s %-6s %s\n", labels[x.Status], x.ID, x.Title)
			fmt.Fprintf(w, "      found: %s\n", x.Measured)
			if x.Status != Pass && x.Status != NotApplicable && x.Requirement != "" {
				fmt.Fprintf(w, "      needs: %s\n", x.Requirement)
			}
			for _, n := range x.Notes {
				fmt.Fprintf(w, "      note:  %s\n", n)
			}
			if x.Fix != "" && x.Status != Pass && x.Status != NotApplicable {
				fmt.Fprintf(w, "      fix:   %s\n", x.Fix)
			}
			if x.AcceptedBy != "" {
				fmt.Fprintf(w, "      warning accepted by %s\n", x.AcceptedBy)
			}
			if x.AcceptWith != "" {
				fmt.Fprintf(w, "      if both sides accept this result, the entry needs %s\n", x.AcceptWith)
			}
		}
	}
	if len(r.Changed) > 0 {
		fmt.Fprintf(w, "\nSettings changed from the defaults (%d)\n", len(r.Changed))
		for _, c := range r.Changed {
			fmt.Fprintf(w, "  %s: %s (default %s)\n", c.Setting, c.Value, c.Default)
		}
	}
	for _, n := range r.CleanupNotes {
		fmt.Fprintf(w, "\nCLEANUP: %s\n", n)
	}
	fmt.Fprintf(w, "\nOverall: %s\n", r.Verdict)
}

// Summary is a short count, such as "9 pass, 2 warn".
func (c Component) Summary() string {
	var p []string
	for _, s := range []Status{Pass, Warn, Fail, Missing, NotChecked} {
		if n := c.Counts[s]; n > 0 {
			p = append(p, fmt.Sprintf("%d %s", n, strings.ToLower(labels[s])))
		}
	}
	return strings.Join(p, ", ")
}

//go:embed report.html.tmpl
var htmlSrc string

var htmlTmpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"notice": func() string { return BetaNotice },
	"label":  func(s Status) string { return labels[s] },
	"time":   func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"slug":   func(s string) string { return strings.ToLower(strings.ReplaceAll(s, " ", "-")) },
	"open":   func(s Status) bool { return s != Pass && s != NotApplicable },
}).Parse(htmlSrc))

// HTML writes a single self-contained page with no external resources.
func (r *Report) HTML(w io.Writer) error { return htmlTmpl.Execute(w, r) }
