package k8s_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The reset runs at 03:00 UTC, one run at a time, and is stopped before the demo agent's 03:10 run (ADR 0060). It
// rebuilds only the database its confirmation names, and checks the gateway at the in-cluster Service: the public
// host goes through Traefik, which answers even when the gateway is down, so the reset would refuse every night.
func TestCronJob_ResetRunsBeforeDemoAt0300(t *testing.T) {
	c := find(t, "CronJob", "allowance-reset")
	for field, want := range map[string]string{"schedule": "0 3 * * *", "timeZone": "Etc/UTC", "concurrencyPolicy": "Forbid"} {
		if got := dig(c, "spec", field); got != want {
			t.Errorf("spec.%s = %v, want %q", field, got, want)
		}
	}
	if d, _ := dig(c, "spec", "jobTemplate", "spec", "activeDeadlineSeconds").(int); d <= 0 || d > 600 {
		t.Errorf("activeDeadlineSeconds %d, want 1-600 so the reset has ended before the demo at 03:10", d)
	}

	ctr := containers(t)["allowance-reset/resetdemo"]
	if ctr == nil {
		t.Fatal("no container resetdemo in the CronJob allowance-reset")
	}
	if cmd := list(dig(ctr, "command")); !slices.Equal(cmd, []any{"resetdemo"}) {
		t.Errorf("command %v, want [resetdemo] from the gateway image", cmd)
	}
	var from []string
	for _, e := range list(dig(ctr, "envFrom")) {
		for _, ref := range []string{"configMapRef", "secretRef"} {
			if n, ok := dig(e, ref, "name").(string); ok {
				from = append(from, n)
			}
		}
	}
	if !slices.Equal(from, []string{"allowance-config", "allowance-secrets"}) {
		t.Errorf("envFrom names %v, want allowance-config and allowance-secrets", from)
	}
	env := map[string]any{}
	for _, e := range list(dig(ctr, "env")) {
		env[dig(e, "name").(string)] = dig(e, "value")
	}
	if got := env["ALLOWANCE_GATEWAY_URL"]; got != "http://gateway:8081" {
		t.Errorf("ALLOWANCE_GATEWAY_URL = %v, want the in-cluster Service http://gateway:8081", got)
	}

	var postgresDB any
	for _, e := range list(dig(containers(t)["postgres/postgres"], "env")) {
		if dig(e, "name") == "POSTGRES_DB" {
			postgresDB = dig(e, "value")
		}
	}
	if got := configData(t)["ALLOWANCE_RESET_CONFIRM"]; got != "allowance_demo" || got != postgresDB {
		t.Errorf("ALLOWANCE_RESET_CONFIRM = %q, want allowance_demo, the hosted database (POSTGRES_DB %v)", got, postgresDB)
	}
}

// Nothing in the cluster stops the gateway yet, so the manifest writes the order the operator keeps, and the reset
// refuses while the gateway answers (ADR 0060).
func TestCronJob_ResetOrderIsWritten(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(base, "reset-cronjob.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text, at := string(raw), -1
	for _, step := range []string{"scale deployment/gateway --replicas=0", "create job --from=cronjob/allowance-reset", "scale deployment/gateway --replicas=1"} {
		i := strings.Index(text, step)
		if i <= at {
			t.Fatalf("reset-cronjob.yaml does not name %q after the step before it", step)
		}
		at = i
	}
}
