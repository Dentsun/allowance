package k8s_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fakeKubectl logs each call's arguments, answers current-context with FAKE_CONTEXT (an error when it is empty),
// prints a stub manifest for a create and reads the manifest an apply is given.
const fakeKubectl = `printf '%s\n' "$*" >> "$FAKE_LOG"
case " $* " in
  *" config current-context "*)
    [ -n "$FAKE_CONTEXT" ] || { echo "error: current-context is not set" >&2; exit 1; }
    echo "$FAKE_CONTEXT" ;;
  *" create "*) printf 'apiVersion: v1\nkind: Stub\n' ;;
  *" apply "*) cat >/dev/null ;;
esac
`

type secretsRun struct {
	file, log string
	out       string
	err       error
}

// runHostedSecrets runs make hosted-secrets against the fake kubectl.
func runHostedSecrets(t *testing.T, dir, context string, env ...string) secretsRun {
	t.Helper()
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not on PATH")
	}
	return runMake(t, dir, context, "hosted-secrets", nil, env...)
}

// runMake runs a make target against the fake kubectl. Every path is given with forward slashes,
// since bash reads a backslash as an escape, and the fake runs through bash so neither its exec bit nor a shebang
// matters. The caller's own faucet and relayer keys, HOSTED_CONTEXT and any outer make's flags are left out of the
// environment, and HOSTED_CONTEXT is also emptied on the make line.
func runMake(t *testing.T, dir, context, target string, makeArgs []string, env ...string) secretsRun {
	t.Helper()
	for _, tool := range []string{"make", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	fake := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(fake, []byte(fakeKubectl), 0o600); err != nil {
		t.Fatal(err)
	}
	r := secretsRun{file: filepath.ToSlash(filepath.Join(dir, "hosted.env")), log: filepath.ToSlash(filepath.Join(dir, "kubectl.log"))}
	args := append([]string{"-C", "../..", target, "KUBECTL=bash " + filepath.ToSlash(fake), "HOSTED_SECRETS_FILE=" + r.file, "HOSTED_CONTEXT="}, makeArgs...)
	cmd := exec.Command("make", args...) //nolint:gosec // G204: the paths are the test's own temp files
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "ALLOWANCE_FAUCET_KEY", "ALLOWANCE_RELAYER_KEY", "MAKEFLAGS", "MFLAGS", "MAKELEVEL", "HOSTED_CONTEXT", "FAKE_CONTEXT", "FAKE_LOG":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, append([]string{"FAKE_CONTEXT=" + context, "FAKE_LOG=" + r.log}, env...)...)
	out, err := cmd.CombinedOutput()
	r.out, r.err = string(out), err
	return r
}

func (r secretsRun) calls(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(r.log)
	if err != nil {
		t.Fatalf("the fake kubectl was never called: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// The context check comes before anything is written or applied, so another cluster never gets a Secret and no
// file of values is left behind.
func TestHostedSecrets_RefusesOtherContext(t *testing.T) {
	for _, context := range []string{"docker-desktop", ""} {
		r := runHostedSecrets(t, t.TempDir(), context)
		if r.err == nil || !strings.Contains(r.out, "hosted-secrets: refusing context") || !strings.Contains(r.out, "only a k3d-* context is allowed") {
			t.Errorf("context %q: %v, output %q; want a refusal", context, r.err, r.out)
		}
		if calls := r.calls(t); len(calls) != 1 || calls[0] != "config current-context" {
			t.Errorf("context %q: kubectl calls %q, want only config current-context", context, calls)
		}
		if _, err := os.Stat(r.file); !os.IsNotExist(err) {
			t.Errorf("context %q: the secrets file was written (%v)", context, err)
		}
	}
}

func TestHostedSecrets_K3dContext_WritesOnceAndPrintsNoValue(t *testing.T) {
	dir := t.TempDir()
	r := runHostedSecrets(t, dir, "k3d-allowance")
	if r.err != nil {
		t.Fatalf("make hosted-secrets: %v\n%s", r.err, r.out)
	}
	written, err := os.ReadFile(r.file)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(written)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		values[k] = v
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, k := range []string{"ALLOWANCE_JWT_KEY", "ALLOWANCE_MASTER_KEY", "ALLOWANCE_PG_PASSWORD"} {
		if !hex64.MatchString(values[k]) {
			t.Errorf("%s is not 64 hex characters", k)
		}
	}
	if want := "postgres://allowance:" + values["ALLOWANCE_PG_PASSWORD"] + "@postgres:5432/allowance_demo?sslmode=disable"; values["ALLOWANCE_DATABASE_URL"] != want {
		t.Error("ALLOWANCE_DATABASE_URL does not hold the generated Postgres password")
	}
	if len(values) != 4 {
		t.Errorf("the file has keys %d, want only the four generated ones while no faucet or relayer key is set", len(values))
	}
	for k, v := range values {
		if strings.Contains(r.out, v) {
			t.Errorf("make's output shows the value of %s", k)
		}
	}
	for _, c := range r.calls(t) {
		if (strings.Contains(c, "create") || strings.Contains(c, "apply")) && !strings.Contains(c, "--context k3d-allowance") {
			t.Errorf("kubectl %q does not name the k3d context", c)
		}
	}
	again := runHostedSecrets(t, dir, "k3d-allowance")
	if rewritten, err := os.ReadFile(r.file); again.err != nil || err != nil || !bytes.Equal(rewritten, written) {
		t.Errorf("a second run changed the file or failed: %v, %v", again.err, err)
	}
}

// A faucet or relayer key set in the environment goes into the file, and never into make's output.
func TestHostedSecrets_TakesFaucetKeyFromTheEnvironment(t *testing.T) {
	key := strings.Repeat("ab", 32)
	r := runHostedSecrets(t, t.TempDir(), "k3d-allowance", "ALLOWANCE_FAUCET_KEY="+key)
	if r.err != nil {
		t.Fatalf("make hosted-secrets: %v\n%s", r.err, r.out)
	}
	written, err := os.ReadFile(r.file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), "\nALLOWANCE_FAUCET_KEY="+key+"\n") || strings.Contains(string(written), "ALLOWANCE_RELAYER_KEY") {
		t.Error("the file must hold the faucet key from the environment and no relayer line")
	}
	if strings.Contains(r.out, key) {
		t.Error("make's output shows the faucet key")
	}
}
