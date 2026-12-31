// Command preflight checks that an environment is ready for a self-managed
// Materialize install.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	preflight "github.com/MaterializeInc/self-managed-preflight"
	"github.com/MaterializeInc/self-managed-preflight/internal/cluster"
	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
	"github.com/MaterializeInc/self-managed-preflight/internal/run"
)

var version = "dev"

const usage = `Checks that an environment is ready for a self-managed Materialize install.

` + report.BetaNotice + `

  preflight run           run every check and write the report
  preflight check-config  check configuration files without testing anything
  preflight defaults      print the default configuration, thresholds included
  preflight example       print a values file to fill in
  preflight cleanup       remove test data left by a run that was killed
  preflight guide         print the guide for AI agents: rules, steps, report format
  preflight version

Run "preflight run -h" for options.

Exit codes for run: 0 ready, 2 not ready, 1 the checker itself failed.
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := 0
	var err error
	switch os.Args[1] {
	case "run":
		code, err = runCmd(ctx, os.Args[2:])
	case "check-config":
		err = checkConfig(os.Args[2:])
	case "defaults":
		_, err = os.Stdout.Write(config.DefaultsYAML)
	case "example":
		fmt.Print(preflight.Example)
	case "guide":
		fmt.Print(preflight.Guide)
	case "cleanup":
		err = cleanup(ctx, os.Args[2:])
	case "probe":
		err = probeCmd(ctx, os.Args[2:])
	case "version":
		fmt.Printf("%s (%s)\n", version, report.Stage)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		code = 1
	}
	os.Exit(code)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func runCmd(ctx context.Context, args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var files, pull list
	o := run.Options{Version: version, RunName: env("PREFLIGHT_RUN_NAME", "")}
	k := &o.Cluster
	fs.Var(&files, "config", "configuration file; may be repeated, later files win")
	secrets := fs.String("secrets-dir", env("PREFLIGHT_SECRETS_DIR", ""), "directory with one file per secret")
	fs.StringVar(&o.OutputDir, "output-dir", env("PREFLIGHT_OUTPUT_DIR", ""), "write report.html, report.json and report.txt here")
	fs.StringVar(&k.Kubeconfig, "kubeconfig", "", "kubeconfig file, when not running in the cluster; otherwise kubectl's own is used, if there is one")
	fs.StringVar(&k.Namespace, "namespace", env("PREFLIGHT_NAMESPACE", ""), "namespace for the test pods")
	fs.StringVar(&k.Image, "image", env("PREFLIGHT_IMAGE", ""), "this checker's image, as the cluster can pull it")
	fs.Var(&pull, "image-pull-secret", "pull secret for the checker's image; may be repeated")
	fs.StringVar(&k.PullPolicy, "image-pull-policy", env("PREFLIGHT_IMAGE_PULL_POLICY", ""), "pull policy for the test pods")
	labels := fs.String("pod-labels", env("PREFLIGHT_POD_LABELS", ""), "labels for the test pods, as a JSON object")
	annotations := fs.String("pod-annotations", env("PREFLIGHT_POD_ANNOTATIONS", ""), "annotations for the test pods, as a JSON object")
	fs.StringVar(&o.ConfigMap, "report-configmap", env("PREFLIGHT_REPORT_CONFIGMAP", ""), "also store the report in this ConfigMap")
	zero := fs.Bool("exit-zero", false, "exit 0 when the checks finish, even if the verdict is not ready")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	k.SecretName = env("PREFLIGHT_SECRET_NAME", "")
	for _, x := range []struct {
		name, v string
		to      *map[string]string
	}{{"pod-labels", *labels, &k.PodLabels}, {"pod-annotations", *annotations, &k.PodAnnotations}} {
		if x.v != "" {
			if err := json.Unmarshal([]byte(x.v), x.to); err != nil {
				return 1, fmt.Errorf("--%s is not a JSON object of text values: %w", x.name, err)
			}
		}
	}
	k.ImagePullSecrets = pull
	if v := os.Getenv("PREFLIGHT_IMAGE_PULL_SECRETS"); v != "" {
		k.ImagePullSecrets = append(k.ImagePullSecrets, strings.Split(v, ",")...)
	}
	c, err := config.Load(files...)
	if err != nil {
		return 1, err
	}
	s, err := probe.LoadSecrets(*secrets)
	if err != nil {
		return 1, err
	}
	ready, err := run.Run(ctx, c, s, o)
	if err != nil {
		return 1, errors.New(report.NewRedactor(s.Sensitive()...).Text(err.Error()))
	}
	if ready || *zero {
		return 0, nil
	}
	return 2, nil
}

func checkConfig(files []string) error {
	c, err := config.Load(files...)
	if err != nil {
		return err
	}
	fmt.Println("The configuration is valid.")
	for _, x := range c.Changed {
		fmt.Printf("  changed: %s: %s (default %s)\n", x.Setting, x.Value, x.Default)
	}
	section := func(title string, l []string) {
		if len(l) > 0 {
			fmt.Printf("\n%s\n  %s\n", title, strings.Join(l, "\n  "))
		}
	}
	inputs, answers := evaluate.Blank(c)
	section("Inputs still needed:", inputs)
	section("Questions still blank (reported as not checked, unless the run can find out by itself):", answers)
	section("Images the cluster must be able to pull:", run.Images(c))
	fmt.Printf("\nA run writes %s.\n", run.Writes(c))
	return nil
}

func cleanup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	dir := fs.String("secrets-dir", env("PREFLIGHT_SECRETS_DIR", ""), "directory with one file per secret")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := probe.LoadSecrets(*dir)
	if err != nil {
		return err
	}
	red := report.NewRedactor(s.Sensitive()...)
	var errs []error
	if s.MetadataURL != "" {
		names, err := probe.CleanDB(ctx, s)
		fmt.Printf("Dropped %d test schema(s) from the database.\n", len(names))
		errs = append(errs, err)
	}
	if s.ObjectStoreURL != "" {
		if err := probe.CleanS3(ctx, s); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Println("Removed test objects from the object store.")
		}
	}
	if err := errors.Join(errs...); err != nil {
		return errors.New(red.Text(err.Error()))
	}
	return nil
}

// probeCmd is what test pods run. It prints progress, then one result line.
func probeCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("no probe named")
	}
	var spec probe.Spec
	if err := json.Unmarshal([]byte(os.Getenv(cluster.PlanEnv)), &spec); err != nil {
		return fmt.Errorf("%s: %w", cluster.PlanEnv, err)
	}
	s, err := probe.LoadSecrets(cluster.MountDir)
	if err != nil {
		return err
	}
	red := report.NewRedactor(s.Sensitive()...)
	logf := func(f string, a ...any) { fmt.Println(red.Text(fmt.Sprintf(f, a...))) }
	var out any
	switch args[0] {
	case "serve":
		return probe.Serve(ctx, spec.Ports, logf)
	case "node":
		out = probe.RunNode(ctx, s, spec)
	case "peers":
		var peers []probe.Peer
		if len(args) != 3 || json.Unmarshal([]byte(args[1]), &peers) != nil {
			return errors.New("bad peers")
		}
		out = probe.RunPeers(ctx, spec, peers, args[2])
	case "swap":
		out = probe.RunSwap(ctx, spec.Swap, "/swapdisk")
	case "database":
		out = probe.RunDB(ctx, s, spec, logf)
	case "object-store":
		out = probe.RunS3(ctx, s, spec, logf)
	case "throughput":
		if len(args) != 4 {
			return errors.New("bad arguments")
		}
		i, e1 := strconv.Atoi(args[1])
		n, e2 := strconv.Atoi(args[2])
		at, e3 := time.Parse(time.RFC3339Nano, args[3])
		if err := errors.Join(e1, e2, e3); err != nil {
			return err
		}
		out = probe.RunThroughput(ctx, s, spec, i, n, at, logf)
	default:
		return fmt.Errorf("unknown probe %q", args[0])
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	fmt.Println(cluster.ResultPrefix + redactJSON(red, b))
	return nil
}

// redactJSON hides secrets inside string values without breaking the JSON.
func redactJSON(red *report.Redactor, b []byte) string {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return "null"
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return red.Text(x)
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = walk(x[k])
			}
		}
		return v
	}
	out, _ := json.Marshal(walk(v))
	return string(out)
}
