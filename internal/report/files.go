package report

import (
	"bytes"
	"fmt"
	"unicode/utf8"
)

// InProgress is what stands in for the report until a run has finished, so
// that an earlier result cannot be taken for the current one.
const InProgress = "IN PROGRESS"

// Start marks a report as unfinished.
func (r *Report) Start() {
	r.Schema, r.Stage, r.Ready, r.Verdict = SchemaVersion, Stage, false, InProgress
	r.Blockers = []string{"This run has not finished. If its job has already ended, the run was cut short and says nothing about the environment, so run it again"}
	r.Components, r.Environment = []Component{}, []Fact{}
}

// Files renders the report in every format, keyed by file name.
func (r *Report) Files() (map[string]string, error) {
	var html, text bytes.Buffer
	if err := r.HTML(&html); err != nil {
		return nil, err
	}
	r.Text(&text)
	js, err := r.JSON()
	if err != nil {
		return nil, err
	}
	return map[string]string{"report.html": html.String(), "report.json": string(js), "report.txt": text.String()}, nil
}

// FilesWithin renders the report in at most size bytes in total. A ConfigMap
// holds 1 MiB, and with many nodes the notes alone can be larger than that.
// where says where the full version is.
func (r *Report) FilesWithin(size int, where string) (map[string]string, error) {
	files, err := r.Files()
	for _, lim := range []struct{ notes, length int }{{50, 1000}, {20, 500}, {8, 300}, {3, 200}, {1, 100}} {
		if err != nil {
			return nil, err
		}
		total := 0
		for _, f := range files {
			total += len(f)
		}
		if total <= size {
			return files, nil
		}
		files, err = r.shortened(lim.notes, lim.length, where).Files()
	}
	return files, err
}

func (r *Report) shortened(notes, length int, where string) *Report {
	cut := func(s string) string {
		if len(s) <= length {
			return s
		}
		s = s[:length]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		return s + "..."
	}
	short := *r
	short.Components = nil
	for _, c := range r.Components {
		rs := append([]Result{}, c.Results...)
		for i := range rs {
			x := &rs[i]
			all := x.Notes
			x.Notes = nil
			for _, s := range all[:min(notes, len(all))] {
				x.Notes = append(x.Notes, cut(s))
			}
			if n := len(all) - notes; n > 0 {
				x.Notes = append(x.Notes, fmt.Sprintf("%s left out here to keep the report small. %s", plural(n, "more note was", "more notes were"), where))
			}
			x.Measured = cut(x.Measured)
		}
		c.Results = rs
		short.Components = append(short.Components, c)
	}
	short.CleanupNotes = nil
	for _, s := range r.CleanupNotes[:min(notes, len(r.CleanupNotes))] {
		short.CleanupNotes = append(short.CleanupNotes, cut(s))
	}
	if n := len(r.CleanupNotes) - notes; n > 0 {
		short.CleanupNotes = append(short.CleanupNotes, fmt.Sprintf("%s left out here. %s", plural(n, "more note was", "more notes were"), where))
	}
	return &short
}
