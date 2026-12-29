package evaluate

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
)

// Blank lists the inputs and answers that a person still has to supply. It
// leaves out credentials, which are not in the configuration.
func Blank(c *config.Config) (inputs, answers []string) {
	f := &Facts{Now: time.Now()}
	f.Has.MetadataURL, f.Has.ObjectStoreURL, f.Has.RestoreKeys, f.Has.CABundle, f.Has.AdminPassword = true, true, true, true, true
	for _, x := range (evaluator{c, f}).inputs() {
		if x.ID != "IN-1" && x.Status == report.Missing && c.Checks[x.ID].Required {
			if x.ID == "IN-2" {
				x.Fix += " Not needed if your license key carries one."
			}
			inputs = append(inputs, x.ID+" "+x.Title+": "+x.Fix)
		}
	}
	if c.Inputs.PrivateCertificates == "" && c.Checks["IN-6"].Required {
		inputs = append(inputs, "IN-6 Private CA bundle: Set inputs.privateCertificates to yes or no. Not needed if ca-bundle.pem is in the secret.")
	}
	optional := map[string]bool{ // only asked for in some cases
		"kubernetes.versionVendorSupported": true,
		"kubernetes.installerCanInstall":    c.Inputs.Installer.User != "",
		"kubernetes.swapDisk":               c.Inputs.Swap == config.No,
		"network.chartsAndImagesMirrored":   c.Answers.Network.Disconnected != config.Yes,
		"network.telemetryDisabled":         c.Answers.Network.Disconnected != config.Yes,
	}
	b, _ := yaml.Marshal(c.Answers)
	var m map[string]any
	_ = yaml.Unmarshal(b, &m)
	var walk func(v any, path string)
	walk = func(v any, path string) {
		if m, ok := v.(map[string]any); ok {
			for k, x := range m {
				walk(x, strings.TrimPrefix(path+"."+k, "."))
			}
			return
		}
		if s := fmt.Sprint(v); (s == "" || s == "0") && !optional[path] {
			answers = append(answers, "answers."+path)
		}
	}
	walk(m, "")
	sort.Strings(answers)
	return inputs, answers
}
