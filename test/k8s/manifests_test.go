// Package k8s_test checks the hosted Kustomize base (ADR 0059) and make hosted-secrets without a cluster: the
// manifests are read as YAML and kubectl is a fake. make k3d-check applies them for real.
package k8s_test

import (
	"bufio"
	"errors"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/Dentsun/allowance/internal/config"
)

const base = "../../deploy/k8s/allowance"

// secretKeys are the keys of the Secret allowance-secrets, which make hosted-secrets owns.
var secretKeys = []string{
	"ALLOWANCE_JWT_KEY", "ALLOWANCE_MASTER_KEY", "ALLOWANCE_DATABASE_URL", "ALLOWANCE_PG_PASSWORD",
	"ALLOWANCE_FAUCET_KEY", "ALLOWANCE_RELAYER_KEY",
}

type doc = map[string]any

// readDocs parses every YAML document in one file of the base.
func readDocs(t *testing.T, name string) []doc {
	t.Helper()
	f, err := os.Open(filepath.Join(base, name)) //nolint:gosec // G304: a file of the base
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var docs []doc
	dec := yaml.NewDecoder(f)
	for {
		var d doc
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

// yamlFiles are the base's YAML file names, sorted.
func yamlFiles(t *testing.T) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(base, "*.yaml"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no YAML in %s: %v", base, err)
	}
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	return names
}

// resources are every document the kustomization applies.
func resources(t *testing.T) []doc {
	t.Helper()
	var all []doc
	for _, name := range yamlFiles(t) {
		if name != "kustomization.yaml" {
			all = append(all, readDocs(t, name)...)
		}
	}
	return all
}

func find(t *testing.T, kind, name string) doc {
	t.Helper()
	for _, d := range resources(t) {
		if d["kind"] == kind && dig(d, "metadata", "name") == name {
			return d
		}
	}
	t.Fatalf("no %s %s in the base", kind, name)
	return nil
}

// dig follows map keys (strings) and list indexes (ints) down a document; a missing step gives nil.
func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(doc)
			if !ok {
				return nil
			}
			v = m[k]
		case int:
			l, ok := v.([]any)
			if !ok || k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func configData(t *testing.T) map[string]string {
	t.Helper()
	data, _ := dig(find(t, "ConfigMap", "allowance-config"), "data").(doc)
	out := map[string]string{}
	for k, v := range data {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("ConfigMap value %s is %T, want a quoted string", k, v)
		}
		out[k] = s
	}
	return out
}

func TestManifests_KustomizeFilesParse(t *testing.T) {
	var listed []string
	for _, r := range list(dig(readDocs(t, "kustomization.yaml")[0], "resources")) {
		s, _ := r.(string)
		listed = append(listed, s)
	}
	var want []string
	for _, name := range yamlFiles(t) {
		if name != "kustomization.yaml" {
			want = append(want, name)
		}
		readDocs(t, name)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, want) {
		t.Errorf("kustomization resources %v, want exactly the base's other YAML files %v", listed, want)
	}
	if _, err := os.Stat(filepath.Join(base, "secrets.example.env")); err != nil {
		t.Errorf("the Secret's key list is missing: %v", err)
	}
}

func TestManifests_SecretHasNoValues(t *testing.T) {
	f, err := os.Open(filepath.Join(base, "secrets.example.env"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var keys []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok || value != "" {
			t.Errorf("secrets.example.env line %q: want NAME= with no value", line)
		}
		keys = append(keys, name)
	}
	if !slices.Equal(keys, secretKeys) {
		t.Errorf("secrets.example.env keys %v, want %v", keys, secretKeys)
	}
	secretish := regexp.MustCompile(`KEY|PASSWORD|DATABASE_URL`)
	for _, d := range resources(t) {
		if d["kind"] == "Secret" {
			t.Errorf("the base holds Secret %v: make hosted-secrets owns it, and apply -k would blank it", dig(d, "metadata", "name"))
		}
		for _, field := range []string{"data", "stringData"} {
			m, _ := dig(d, field).(doc)
			for k, v := range m {
				if secretish.MatchString(k) && v != nil && v != "" {
					t.Errorf("%v %v has a value under %s.%s", d["kind"], dig(d, "metadata", "name"), field, k)
				}
			}
		}
	}
}

// containers are every container and init container of the base's Deployments, StatefulSets and CronJobs, by
// "<workload>/<container>".
func containers(t *testing.T) map[string]doc {
	t.Helper()
	out := map[string]doc{}
	for _, d := range resources(t) {
		pod := []any{"spec", "template", "spec"}
		switch d["kind"] {
		case "Deployment", "StatefulSet":
		case "CronJob":
			pod = []any{"spec", "jobTemplate", "spec", "template", "spec"}
		default:
			continue
		}
		for _, field := range []string{"initContainers", "containers"} {
			for _, c := range list(dig(d, append(pod, field)...)) {
				m, _ := c.(doc)
				out[dig(d, "metadata", "name").(string)+"/"+dig(m, "name").(string)] = m
			}
		}
	}
	return out
}

func TestManifests_ResourcesHaveMemoryLimits(t *testing.T) {
	cs := containers(t)
	if len(cs) < 3 {
		t.Fatalf("found containers %v, want Postgres, the gateway and its wait for Postgres", slices.Sorted(maps.Keys(cs)))
	}
	for name, c := range cs {
		for _, kind := range []string{"requests", "limits"} {
			if dig(c, "resources", kind, "memory") == nil {
				t.Errorf("container %s has no memory %s", name, kind)
			}
		}
	}
}

func TestManifests_GatewayHostedFlags(t *testing.T) {
	data := configData(t)
	for k, want := range map[string]string{"ALLOWANCE_HOSTED": "true", "ALLOWANCE_ENV": "production", "ALLOWANCE_CHAIN_ID": "84532"} {
		if data[k] != want {
			t.Errorf("%s = %q, want %q", k, data[k], want)
		}
	}
	public, err := url.Parse(data["ALLOWANCE_PUBLIC_URL"])
	if err != nil || public.Scheme != "https" {
		t.Fatalf("ALLOWANCE_PUBLIC_URL %q is not https", data["ALLOWANCE_PUBLIC_URL"])
	}
	if host := dig(find(t, "Ingress", "gateway"), "spec", "rules", 0, "host"); host != public.Host {
		t.Errorf("the Ingress host %v differs from the public URL's %s", host, public.Host)
	}
	drizzle, err := url.Parse(data["ALLOWANCE_ISSUER_DRIZZLE_URL"])
	if err != nil || drizzle.Scheme != "https" || drizzle.Host == public.Host {
		t.Errorf("ALLOWANCE_ISSUER_DRIZZLE_URL %q: want https on Drizzle's own host", data["ALLOWANCE_ISSUER_DRIZZLE_URL"])
	}
	for _, name := range yamlFiles(t) {
		raw, err := os.ReadFile(filepath.Join(base, name)) //nolint:gosec // G304: a file of the base, by glob
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "ALLOWANCE_MODEL_API_KEY") {
			t.Errorf("%s names ALLOWANCE_MODEL_API_KEY; a hosted gateway refuses one", name)
		}
	}
	for _, k := range secretKeys {
		if _, ok := data[k]; ok {
			t.Errorf("the ConfigMap holds the secret %s", k)
		}
	}
	var from []string
	for _, e := range list(dig(containers(t)["gateway/gateway"], "envFrom")) {
		for _, ref := range []string{"configMapRef", "secretRef"} {
			if n, ok := dig(e, ref, "name").(string); ok {
				from = append(from, n)
			}
		}
	}
	if !slices.Equal(from, []string{"allowance-config", "allowance-secrets"}) {
		t.Errorf("the gateway's envFrom names %v, want allowance-config and allowance-secrets", from)
	}
}

// One process holds the relayer's nonce and the rate limiters, so a rollout must never run two gateways.
func TestManifests_GatewaySingleReplica(t *testing.T) {
	d := find(t, "Deployment", "gateway")
	if r := dig(d, "spec", "replicas"); r != 1 {
		t.Errorf("replicas %v, want 1", r)
	}
	if s := dig(d, "spec", "strategy", "type"); s != "Recreate" {
		t.Errorf("strategy %v, want Recreate", s)
	}
}

// The ConfigMap, with dummy Secret values, is a configuration the gateway accepts: an http URL, a bad CIDR or a bad
// address fails here before a cluster sees it.
func TestManifests_ConfigMapPassesConfigLoad(t *testing.T) {
	for _, name := range []string{"ALLOWANCE_MODEL_API_KEY", "ALLOWANCE_SELLER_HTTP_HOSTS", "ALLOWANCE_SELLER_PRIVATE_HOSTS", "ALLOWANCE_PAYMENT_PROVIDERS", "ALLOWANCE_FAUCET_KEY", "ALLOWANCE_RELAYER_KEY", "ALLOWANCE_REAL_MONEY"} {
		t.Setenv(name, "")
	}
	for k, v := range configData(t) {
		t.Setenv(k, v)
	}
	t.Setenv("ALLOWANCE_JWT_KEY", strings.Repeat("j", 32))
	t.Setenv("ALLOWANCE_MASTER_KEY", strings.Repeat("m", 32))
	t.Setenv("ALLOWANCE_DATABASE_URL", "postgres://allowance:dummy@postgres:5432/allowance_demo?sslmode=disable")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load refuses the ConfigMap: %v", err)
	}
	if !cfg.Hosted || cfg.FaucetOn() {
		t.Errorf("hosted %v, faucet on %v; want hosted with the faucet off until its key is set", cfg.Hosted, cfg.FaucetOn())
	}
}
