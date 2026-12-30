package report

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

// accept decides whether the acceptances on file cover this warning. People
// accept a result they have seen, so a later one that is worse, or that has
// another cause, needs a new decision.
func accept(x *Result, on []config.AcceptedWarning) {
	var outside []Value
	for _, v := range x.Values {
		if v.Outside {
			outside = append(outside, v)
		}
	}
	other := x.OtherCause || len(outside) == 0
	var by, why []string
	use := func(a config.AcceptedWarning) {
		s := a.Customer + " and " + a.Materialize
		if a.Note != "" {
			s += " (" + a.Note + ")"
		}
		if !slices.Contains(by, s) {
			by = append(by, s)
		}
	}
	covered := true
	if len(outside) > 0 {
		covered = false
		for _, a := range on {
			if len(a.Limits) == 0 {
				continue
			}
			gaps := uncovered(x, a, outside)
			if len(gaps) == 0 {
				covered = true
				use(a)
				break
			}
			why = append(why, gaps...)
		}
		if !covered && len(why) == 0 {
			why = append(why, "it gives no limits")
		}
	}
	if other {
		i := slices.IndexFunc(on, func(a config.AcceptedWarning) bool { return len(a.Limits) == 0 })
		if i >= 0 {
			use(on[i])
		} else {
			covered = false
			why = append(why, "it has limits, and this warning is not only about a number")
		}
	}
	if covered {
		x.AcceptedBy = strings.Join(by, "; ")
		return
	}
	if len(on) > 0 {
		x.Notes = append(x.Notes, "An acceptance is on file, but it does not cover this result: "+strings.Join(why, ", ")+".")
	}
	if len(outside) > 0 {
		var l []string
		for _, v := range outside {
			l = append(l, v.Name+": "+outward(x.ID, v))
		}
		x.AcceptWith = "limits: {" + strings.Join(l, ", ") + "}"
		if x.FarTooSlow {
			x.AcceptWith += ", farTooSlow: true"
		}
		if other {
			x.AcceptWith += ", and a second entry without limits for the rest"
		}
	}
}

func uncovered(x *Result, a config.AcceptedWarning, outside []Value) (gaps []string) {
	for _, v := range outside {
		lim, ok := a.Limits[v.Name]
		higher := config.Measures[x.ID][v.Name] == config.HigherIsBetter
		switch got := outward(x.ID, v); {
		case !ok:
			gaps = append(gaps, fmt.Sprintf("it has no limit for %s, which is %s", v.Name, got))
		case higher && v.Value < lim:
			gaps = append(gaps, fmt.Sprintf("%s is %s, accepted down to %s", v.Name, got, number(lim)))
		case !higher && v.Value > lim:
			gaps = append(gaps, fmt.Sprintf("%s is %s, accepted up to %s", v.Name, got, number(lim)))
		}
	}
	if x.FarTooSlow && !a.FarTooSlow {
		gaps = append(gaps, "it does not say farTooSlow: true")
	}
	return
}

// outward writes a value with three digits, rounded so that a limit copied
// from the report covers the result it came from.
func outward(id string, v Value) string {
	if v.Value == 0 || math.IsInf(v.Value, 0) || math.IsNaN(v.Value) {
		return number(v.Value)
	}
	step := math.Pow(10, math.Floor(math.Log10(math.Abs(v.Value)))-2)
	step = min(step, 1)
	round := math.Ceil
	if config.Measures[id][v.Name] == config.HigherIsBetter {
		round = math.Floor
	}
	if r := math.Round(v.Value/step) * step; math.Abs(r-v.Value) < 1e-9*math.Abs(v.Value) {
		return number(r)
	}
	return number(round(v.Value/step) * step)
}

func number(v float64) string {
	s, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 12, 64), 64)
	return strconv.FormatFloat(s, 'f', -1, 64)
}
