package config

import (
	"strings"
	"testing"
)

func TestDefaultsLoad(t *testing.T) {
	c, err := Parse()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Changed) != 0 {
		t.Errorf("defaults report changes: %v", c.Changed)
	}
	if c.Num("DB-1", "p99PassMs") != 20 {
		t.Error("wrong default")
	}
}

func TestOverride(t *testing.T) {
	c, err := Parse([]byte("checks: {DB-1: {thresholds: {p99PassMs: 35}}, SW-7: {thresholds: {sysctls: {vm.swappiness: 60, vm.min_free_kbytes: 1.048576e+06}}}}\ninputs: {swap: true, nodeSelector: {a/b: c}}"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Num("DB-1", "p99PassMs") != 35 || c.Num("DB-1", "p50PassMs") != 5 {
		t.Error("override must change one value and keep the rest")
	}
	if c.Inputs.Swap != Yes || c.Inputs.NodeSelector["a/b"] != "c" {
		t.Error("inputs not read")
	}
	if len(c.Changed) != 2 || c.Changed[0].Setting != "checks.DB-1.thresholds.p99PassMs" || c.Changed[0].Default != "20" {
		t.Errorf("changes = %+v", c.Changed)
	}
}

func TestRejects(t *testing.T) {
	for name, y := range map[string]string{
		"unknown setting":               "checks: {DB-1: {thresholds: {p99PassMS: 35}}}",
		"unknown setting ":              "chekcs: {}",
		"expected a number":             "checks: {DB-1: {thresholds: {p99PassMs: fast}}}",
		"must not be negative":          "checks: {DB-1: {thresholds: {p99PassMs: -1}}}",
		"expected pass, warn or fail":   "checks: {OS-8: {thresholds: {single: maybe}}}",
		"must be fail or warn":          "checks: {OS-8: {onFail: {production: pass}}}",
		"tooSlow: must be fail or warn": "checks: {DB-1: {thresholds: {tooSlow: pass}}}",
		"needs a named person in both":  "verdict: {acceptedWarnings: [{check: DB-1, customer: A}]}",
		"is not one of":                 "answers: {objectStorage: {redundancy: triple}}",
		"quotes around text":            "checks: {K8-1: {thresholds: {minimum: 1.31}}}",
		"no value named":                "verdict: {acceptedWarnings: [{check: DB-1, customer: A, materialize: B, limits: {p99: 1}}]}",
		"Leave limits out":              "verdict: {acceptedWarnings: [{check: OS-8, customer: A, materialize: B, limits: {p99: 1}}]}",
		"kernel.x: expected a number":   "checks: {SW-7: {thresholds: {sysctls: {kernel.x: '5'}}}}",
		"cpu: expected a number":        "checks: {ND-2: {thresholds: {clusterSizes: {1cc: {cpu: '1', memoryMiB: 1}}}}}",
		"memoryMiB is missing":          "checks: {ND-2: {thresholds: {clusterSizes: {1cc: {cpu: 1}}}}}",
		"item 2: expected a number":     "checks: {NW-2: {thresholds: {ports: [1, '2']}}}",
		"item 1: iops is missing":       "checks: {DB-4: {thresholds: {sizes: [{maxObjects: 5}]}}}",
		"item 1: expected text":         "checks: {DB-12: {thresholds: {ignoreUsers: [5]}}}",
		"must be more than 0":           "run: {database: {maxWriteGiB: 0}}",
		"must be at least 1":            "run: {database: {durationSeconds: 0}}",
	} {
		_, err := Parse([]byte(y))
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(name)) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Every threshold must be reachable from a configuration file.
func TestEveryThresholdCanBeChanged(t *testing.T) {
	c, _ := Parse()
	for id := range c.Checks {
		m := map[string]any{}
		c.Thresholds(id, &m)
		for k, v := range m {
			var nv string
			switch x := v.(type) {
			case int, float64:
				nv = "7.5"
			case bool:
				nv = map[bool]string{true: "false", false: "true"}[x]
			case string:
				if severityWords[x] {
					nv = map[string]string{"pass": "warn", "warn": "fail", "fail": "warn"}[x]
				} else {
					nv = `"other"`
				}
			default:
				continue
			}
			d, err := Parse([]byte("checks: {" + id + ": {thresholds: {" + k + ": " + nv + "}}}"))
			if err != nil {
				t.Errorf("%s.%s: %v", id, k, err)
			} else if len(d.Changed) != 1 {
				t.Errorf("%s.%s: change not reported", id, k)
			}
		}
	}
}
