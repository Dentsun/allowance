package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/brain"
)

func TestRun_RefusesWhatItCannotRun(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("name: x\nbogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		args []string
		want string
	}{
		"the llm brain":      {[]string{"--brain=llm"}, "ALLOWANCE_ENV"},
		"no scenario":        {[]string{"--brain=script"}, "--scenario"},
		"a missing file":     {[]string{"--scenario=" + filepath.Join(dir, "nope.yaml")}, "nope.yaml"},
		"an invalid file":    {[]string{"--scenario=" + bad}, "bogus"},
		"an unknown flag":    {[]string{"--wat"}, "wat"},
		"an unknown brain":   {[]string{"--brain=magic", "--scenario=x.yaml"}, "magic"},
		"positional garbage": {[]string{"--scenario=x.yaml", "extra"}, "extra"},
	}
	for name, c := range cases {
		err := run(context.Background(), c.args, func(string) string { return "" }, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one mentioning %q", name, err, c.want)
		}
	}
}

func env(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

// llmEnv is an environment where --brain=llm may run; a test removes or changes the one thing it is about.
func llmEnv(override ...string) func(string) string {
	base := []string{"ALLOWANCE_ENV", "local", "ALLOWANCE_MODEL_API_KEY", "sk-ant-test-value", "ALLOWANCE_AGENT_KEY", "alw_test"}
	return env(append(base, override...)...)
}

func TestLLM_RefusesInCI(t *testing.T) {
	err := run(context.Background(), []string{"--brain=llm"}, llmEnv("CI", "true"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "CI") {
		t.Errorf("err = %v, want a refusal that names CI", err)
	}
}

// A hosted gateway runs no model: the refusal comes before CI, the environment and any key is read.
func TestLLM_HostedRefusesBeforeReadingKey(t *testing.T) {
	old := newModel
	newModel = func(brain.Secret, string, int64) brain.Model {
		t.Error("newModel was called on a hosted gateway")
		return nil
	}
	defer func() { newModel = old }()
	for _, hosted := range []string{"true", "yes"} {
		base := llmEnv("ALLOWANCE_HOSTED", hosted, "CI", "true")
		seen := map[string]bool{}
		spy := func(k string) string { seen[k] = true; return base(k) }
		err := run(context.Background(), []string{"--brain=llm"}, spy, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_HOSTED") {
			t.Errorf("ALLOWANCE_HOSTED=%s: err = %v, want a refusal that names ALLOWANCE_HOSTED", hosted, err)
		}
		for _, k := range []string{"ALLOWANCE_MODEL_API_KEY", "CI"} {
			if seen[k] {
				t.Errorf("ALLOWANCE_HOSTED=%s: %s was read before the hosted refusal", hosted, k)
			}
		}
	}
}

func TestLLM_RefusesOutsideLocal(t *testing.T) {
	for _, e := range []string{"production", ""} {
		err := run(context.Background(), []string{"--brain=llm"}, llmEnv("ALLOWANCE_ENV", e), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_ENV") {
			t.Errorf("ALLOWANCE_ENV=%q: err = %v, want a refusal that names ALLOWANCE_ENV", e, err)
		}
	}
}

func TestLLM_MissingKey_PlainError(t *testing.T) {
	cases := map[string]struct{ env, want string }{
		"the model key": {"ALLOWANCE_MODEL_API_KEY", "ALLOWANCE_MODEL_API_KEY"},
		"the agent key": {"ALLOWANCE_AGENT_KEY", "ALLOWANCE_AGENT_KEY"},
	}
	for name, c := range cases {
		err := run(context.Background(), []string{"--brain=llm"}, llmEnv(c.env, ""), io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one that names %s", name, err, c.want)
		}
	}
}

func TestLLM_UnpricedModel_Refused(t *testing.T) {
	err := run(context.Background(), []string{"--brain=llm", "--model=claude-nobody-1"}, llmEnv(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no price") {
		t.Errorf("err = %v, want an unpriced-model refusal", err)
	}
}

func TestLLM_BadSellerFlag_Refused(t *testing.T) {
	for _, v := range []string{"shop", "=http://x", "Shop 3=http://x", "shop=ftp://x", "allowance=http://x"} {
		err := run(context.Background(), []string{"--brain=llm", "--seller-mcp=" + v}, llmEnv(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "seller-mcp") {
			t.Errorf("--seller-mcp=%s: err = %v", v, err)
		}
	}
}

// A real provider against an httptest server that rejects the key: the run fails with the plain sentence and the
// key appears nowhere the operator can see.
func TestLLM_WrongKey_RunFailsPlainlyAndKeyNeverLogged(t *testing.T) {
	const secret = "sk-ant-the-key-that-must-not-leak" //nolint:gosec // test value
	gateway := http.NewServeMux()
	gateway.HandleFunc("POST /runner/tasks/claim", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"0197d0a8-0000-7000-8000-000000000001","prompt":"p","status":"running","max_seconds":30,"max_cost":"0.50"}`)
	})
	mcpSrv := sdk.NewServer(&sdk.Implementation{Name: "allowance", Version: "v1"}, nil)
	gateway.Handle("/mcp", sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return mcpSrv }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	gw := httptest.NewServer(gateway)
	defer gw.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid key `+secret+`"}}`)
	}))
	defer provider.Close()

	old := newModel
	newModel = func(key brain.Secret, model string, maxTokens int64) brain.Model {
		return brain.NewAnthropic(key, model, maxTokens, option.WithBaseURL(provider.URL), option.WithMaxRetries(0))
	}
	defer func() { newModel = old }()

	var out bytes.Buffer
	err := run(context.Background(), []string{"--brain=llm", "--gateway=" + gw.URL}, llmEnv("ALLOWANCE_MODEL_API_KEY", secret), &out)
	if !errors.Is(err, brain.ErrKeyRejected) {
		t.Fatalf("err = %v, want ErrKeyRejected", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(out.String(), secret) {
		t.Errorf("the key leaked: err = %v, out = %s", err, &out)
	}
}

const fundedScenario = "name: x\nagents:\n  - id: a\n    rules: {per_purchase: \"1.50\", daily: \"5.00\", any_seller: true}\n    fund: \"5.00\"\nsteps:\n  - {tool: get_budget}\n"

// A hosted gateway has no operator money to mint: the script brain refuses a fund line before it contacts the gateway.
func TestRunner_FundStep_RefusedWhenHosted(t *testing.T) {
	var calls int
	gw := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer gw.Close()
	file := filepath.Join(t.TempDir(), "funded.yaml")
	if err := os.WriteFile(file, []byte(fundedScenario), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, hosted := range []string{"true", "1"} {
		err := run(context.Background(), []string{"--scenario=" + file, "--gateway=" + gw.URL}, env("ALLOWANCE_HOSTED", hosted), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_HOSTED") {
			t.Errorf("ALLOWANCE_HOSTED=%s: err = %v, want a refusal that names ALLOWANCE_HOSTED", hosted, err)
		}
	}
	err := run(context.Background(), []string{"--scenario=" + file, "--gateway=" + gw.URL}, env("ALLOWANCE_HOSTED", "maybe"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_HOSTED") {
		t.Errorf("an unparseable ALLOWANCE_HOSTED: err = %v, want a refusal that names it", err)
	}
	if calls != 0 {
		t.Errorf("the gateway was called %d times; the refusal must come first", calls)
	}
}
