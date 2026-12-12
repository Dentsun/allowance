package k8s_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/Dentsun/allowance/internal/scenario"
)

const root = "../.."

// minutes reads "M H * * *" as minutes after midnight, so two daily schedules can be compared.
func minutes(t *testing.T, schedule string) int {
	t.Helper()
	f := strings.Fields(schedule)
	if len(f) != 5 || f[2] != "*" || f[3] != "*" || f[4] != "*" {
		t.Fatalf("schedule %q is not a daily M H * * *", schedule)
	}
	m, errM := strconv.Atoi(f[0])
	h, errH := strconv.Atoi(f[1])
	if errM != nil || errH != nil {
		t.Fatalf("schedule %q has no fixed minute and hour", schedule)
	}
	return h*60 + m
}

func strs(v any) []string {
	var out []string
	for _, e := range list(v) {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// The demo runs ten minutes after the reset, once the latest the reset can end (start window plus active deadline) has
// passed, so it never meets a half-rebuilt schema; it runs hosted, so the runner refuses to mint and the faucet is the only money.
func TestCronJob_DemoRunsTenMinutesAfterReset(t *testing.T) {
	reset, demo := find(t, "CronJob", "allowance-reset"), find(t, "CronJob", "allowance-demo")
	for field, want := range map[string]string{"schedule": "10 3 * * *", "timeZone": "Etc/UTC", "concurrencyPolicy": "Forbid"} {
		if got := dig(demo, "spec", field); got != want {
			t.Errorf("spec.%s = %v, want %q", field, got, want)
		}
	}
	gap := minutes(t, dig(demo, "spec", "schedule").(string)) - minutes(t, dig(reset, "spec", "schedule").(string))
	resetStart, _ := dig(reset, "spec", "startingDeadlineSeconds").(int)
	resetActive, _ := dig(reset, "spec", "jobTemplate", "spec", "activeDeadlineSeconds").(int)
	if gap != 10 || resetStart <= 0 || resetActive <= 0 || resetStart+resetActive >= gap*60 {
		t.Errorf("demo starts %d minutes after the reset, which may start %d s late and run %d s; want 10 minutes and a latest end under 600 s", gap, resetStart, resetActive)
	}
	if d, _ := dig(demo, "spec", "jobTemplate", "spec", "activeDeadlineSeconds").(int); d <= 0 || d > 600 {
		t.Errorf("demo activeDeadlineSeconds %d, want 1-600", d)
	}
	env := map[string]any{}
	for _, e := range list(dig(containers(t)["allowance-demo/runner"], "env")) {
		env[dig(e, "name").(string)] = dig(e, "value")
	}
	if env["ALLOWANCE_HOSTED"] != "true" {
		t.Errorf("ALLOWANCE_HOSTED = %v, want true", env["ALLOWANCE_HOSTED"])
	}
	if env["ALLOWANCE_GATEWAY_URL"] != "http://gateway:8081" {
		t.Errorf("ALLOWANCE_GATEWAY_URL = %v, want the in-cluster Service http://gateway:8081", env["ALLOWANCE_GATEWAY_URL"])
	}
}

// The demo shows the product working without a model: the script brain only, no key, and no Secret at all, so the
// Job's environment holds nothing to leak. The scenario it runs is in the image and is one the hosted runner accepts.
func TestCronJob_DemoHasNoModelKeyAndNoLLMBrain(t *testing.T) {
	ctr := containers(t)["allowance-demo/runner"]
	if ctr == nil {
		t.Fatal("no container runner in the CronJob allowance-demo")
	}
	if cmd := strs(dig(ctr, "command")); !slices.Equal(cmd, []string{"runner"}) {
		t.Errorf("command %v, want [runner] from the gateway image", cmd)
	}
	args := strs(dig(ctr, "args"))
	if !slices.Contains(args, "--brain=script") {
		t.Errorf("args %v, want --brain=script", args)
	}
	scenarioFile := ""
	for _, a := range args {
		if strings.Contains(a, "llm") {
			t.Errorf("arg %q names the llm brain", a)
		}
		if v, ok := strings.CutPrefix(a, "--scenario="); ok {
			scenarioFile = v
		}
	}
	if len(list(dig(ctr, "envFrom"))) != 0 {
		t.Error("the demo Job has envFrom; it needs neither the Secret nor the ConfigMap")
	}
	for _, e := range list(dig(ctr, "env")) {
		if name := dig(e, "name").(string); strings.Contains(name, "MODEL") || strings.Contains(name, "KEY") {
			t.Errorf("env %s: the demo has no model key and no key at all", name)
		}
	}

	file, ok := strings.CutPrefix(scenarioFile, "/")
	if !ok {
		t.Fatalf("--scenario=%q, want an absolute path in the image", scenarioFile)
	}
	raw, err := os.ReadFile(filepath.Join(root, "scenarios", filepath.Base(file)))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range sc.Agents {
		if a.Fund != "" {
			t.Errorf("agent %s has a fund line: the hosted runner refuses to mint", a.ID)
		}
	}
	for _, s := range sc.Steps {
		if u, _ := s.Args["url"].(string); s.Tool == "pay_x402" && strings.HasPrefix(u, "http://") {
			t.Errorf("a pay_x402 step to %v: a production gateway refuses plain http sellers and the cluster has no seller", s.Args["url"])
		}
	}
	docker, err := os.ReadFile(filepath.Join(root, "deploy", "compose", "gateway.Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"./cmd/runner", "scenarios/" + filepath.Base(file) + " " + scenarioFile} {
		if !strings.Contains(string(docker), want) {
			t.Errorf("gateway.Dockerfile does not contain %q", want)
		}
	}
}

// Every make target the demo script and the README name is a target of the Makefile.
func TestDemoDoc_CommandsExist(t *testing.T) {
	mk, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^([a-z0-9-]+):`).FindAllStringSubmatch(string(mk), -1) {
		have[m[1]] = true
	}
	named := regexp.MustCompile("`make ([a-z0-9-]+)")
	// The README names other repos' targets elsewhere (Drizzle's make certs), so only its Hosted demo section is read.
	for _, doc := range []string{"README.md", "docs/demo.md"} {
		raw, err := os.ReadFile(filepath.Join(root, doc)) //nolint:gosec // G304: a doc of this repo
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if doc == "README.md" {
			_, section, ok := strings.Cut(text, "\n## Hosted demo\n")
			if !ok {
				t.Fatal("README.md has no Hosted demo section")
			}
			text, _, _ = strings.Cut(section, "\n## ")
		}
		found := named.FindAllStringSubmatch(text, -1)
		if len(found) == 0 {
			t.Errorf("%s names no make target", doc)
		}
		for _, m := range found {
			if !have[m[1]] {
				t.Errorf("%s names `make %s`, which the Makefile does not have", doc, m[1])
			}
		}
	}
	if line := regexp.MustCompile(`(?m)^.*echo "targets: .*$`).FindString(string(mk)); !strings.Contains(line, " k3d-demo") {
		t.Error("k3d-demo is missing from the Makefile's help line")
	}
}

// The context check comes first: another cluster gets no port-forward and no run.
func TestK3dDemo_RefusesOtherContext(t *testing.T) {
	for _, context := range []string{"docker-desktop", ""} {
		r := runMake(t, t.TempDir(), context, "k3d-demo", nil)
		if r.err == nil || !strings.Contains(r.out, "k3d-demo: refusing context") || !strings.Contains(r.out, "only a k3d-* context is allowed") {
			t.Errorf("context %q: %v, output %q; want a refusal", context, r.err, r.out)
		}
		if calls := r.calls(t); len(calls) != 1 || calls[0] != "config current-context" {
			t.Errorf("context %q: kubectl calls %q, want only config current-context", context, calls)
		}
	}
}

// The README's quick start is one command that needs only Docker: a root Compose file that includes the stack, a
// quickstart service in its own profile, and an image that holds allowancectl for it to run.
func TestQuickStartDoc_ServiceExists(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(readme), "\n## Quick start\n")
	if !ok {
		t.Fatal("README.md has no Quick start section")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	if !strings.Contains(section, "docker compose run --rm --build quickstart") {
		t.Error("the Quick start section does not name docker compose run --rm --build quickstart")
	}

	raw, err := os.ReadFile(filepath.Join(root, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Name     string
		Include  []string
		Services map[string]struct {
			Profiles   []string
			Entrypoint []string
			Build      struct{ Context, Dockerfile string }
			DependsOn  map[string]struct{ Condition string } `yaml:"depends_on"`
		}
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("compose.yaml: %v", err)
	}
	if compose.Name != "allowance" || !slices.Contains(compose.Include, "deploy/compose/compose.yml") {
		t.Errorf("compose.yaml name %q and include %v, want the project allowance including deploy/compose/compose.yml", compose.Name, compose.Include)
	}
	q, ok := compose.Services["quickstart"]
	if !ok {
		t.Fatal("compose.yaml has no quickstart service")
	}
	if !slices.Equal(q.Profiles, []string{"quickstart"}) || !slices.Equal(q.Entrypoint, []string{"allowancectl", "quickstart"}) {
		t.Errorf("quickstart profiles %v, entrypoint %v; want the quickstart profile and allowancectl quickstart", q.Profiles, q.Entrypoint)
	}
	if q.Build.Dockerfile != "deploy/compose/gateway.Dockerfile" {
		t.Errorf("quickstart builds %q, want the gateway's Dockerfile", q.Build.Dockerfile)
	}
	for _, dep := range []string{"gateway", "seller"} {
		if q.DependsOn[dep].Condition != "service_healthy" {
			t.Errorf("quickstart does not wait for %s to be healthy", dep)
		}
	}

	docker, err := os.ReadFile(filepath.Join(root, "deploy", "compose", "gateway.Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docker), "./cmd/allowancectl") {
		t.Error("gateway.Dockerfile does not build ./cmd/allowancectl")
	}
}
