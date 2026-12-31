package report

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

func TestLargeReportFitsInAConfigMap(t *testing.T) {
	c, _ := config.Parse()
	x := Result{ID: "NW-2", Title: "Ports", Status: Fail, Measured: "blocked"}
	for i := range 50 * 49 {
		x.Notes = append(x.Notes, fmt.Sprintf("From worker-%d.example.com to worker-%d.example.com, blocked: 2100-2103, 6875-6879.", i/49, i%49))
	}
	y := Result{ID: "NW-6", Title: "Images", Status: Fail, Measured: "blocked"}
	for range 300 {
		y.Notes = append(y.Notes, strings.Repeat("é long error ", 300))
	}
	r := &Report{Started: time.Now()}
	Finish(r, c, []Result{x, y})
	full, err := r.Files()
	if err != nil {
		t.Fatal(err)
	}
	const limit = 900 << 10
	small, err := r.FilesWithin(limit, "See the log.")
	if err != nil {
		t.Fatal(err)
	}
	size := func(m map[string]string) (n int) {
		for _, f := range m {
			n += len(f)
		}
		return
	}
	if size(full) < limit || size(small) > limit {
		t.Errorf("full %d, shortened %d", size(full), size(small))
	}
	for name, f := range small {
		if !strings.Contains(f, "See the log.") {
			t.Errorf("%s does not say that notes were left out", name)
		}
	}
	if len(r.Components[6].Results[1].Notes) != len(x.Notes) {
		t.Error("the full report was changed")
	}
}

func TestUnfinishedReport(t *testing.T) {
	r := &Report{RunID: "abc", RunName: "preflight-2", Started: time.Now()}
	r.Start()
	files, err := r.Files()
	if err != nil {
		t.Fatal(err)
	}
	for name, f := range files {
		if !strings.Contains(f, InProgress) || strings.Contains(f, "READY") || strings.Contains(f, "0001") || !strings.Contains(f, "abc") {
			t.Errorf("%s: %s", name, f)
		}
	}
}

func TestSuggestedLimitsCoverTheResult(t *testing.T) {
	for _, v := range []float64{0.004321, 1.2345, 20, 21.04, 99.96, 1234.5, 48211.7} {
		for id, name := range map[string]string{"DB-1": "p99Ms", "SW-6": "IOPS"} {
			var lim float64
			s := outward(id, Value{Name: name, Value: v})
			fmt.Sscan(s, &lim)
			if better := config.Measures[id][name]; better == config.LowerIsBetter && lim < v || better == config.HigherIsBetter && lim > v || lim < v*0.98 || lim > v*1.02 {
				t.Errorf("%s: %v becomes %s", name, v, s)
			}
		}
	}
}

// Every form of the report says that the checker is in beta, also before the
// run is over.
func TestReportSaysBeta(t *testing.T) {
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	done, started := &Report{}, &Report{}
	Finish(done, c, nil)
	started.Start()
	for name, r := range map[string]*Report{"finished": done, "in progress": started} {
		var text, html bytes.Buffer
		r.Text(&text)
		if err := r.HTML(&html); err != nil {
			t.Fatal(err)
		}
		j, err := r.JSON()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text.String(), BetaNotice) || !strings.Contains(html.String(), BetaNotice) || !strings.Contains(string(j), `"stage": "beta"`) {
			t.Errorf("%s: a report does not say it is a beta", name)
		}
	}
}
