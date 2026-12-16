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
		"the llm brain":      {[]string{"--brain=llm"}, "ALLOWANCE_MODEL_API_KEY"},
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
	base := []string{"ALLOWANCE_MODEL_API_KEY", "sk-ant-test-value", "ALLOWANCE_AGENT_KEY", "alw_test"}
	return env(append(base, override...)...)
}

func TestLLM_CIStillRefuses(t *testing.T) {
	err := run(context.Background(), []string{"--brain=llm"}, llmEnv("CI", "true"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "CI") {
		t.Errorf("err = %v, want a refusal that names CI", err)
	}
}

// A hosted gateway runs no model: the refusal comes before CI, any model setting and any key is read.
func TestLLM_HostedStillRefusesBeforeReadingKey(t *testing.T) {
	old := newModel
	newModel = func(string, string, brain.Secret, string, int64) brain.Model {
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
		for _, k := range []string{"ALLOWANCE_MODEL_API_KEY", "CI", "ALLOWANCE_AGENT_KEY", "ALLOWANCE_MODEL_PROVIDER", "ALLOWANCE_MODEL_BASE_URL", "ALLOWANCE_MODEL_INPUT_PRICE", "ALLOWANCE_MODEL_OUTPUT_PRICE"} {
			if seen[k] {
				t.Errorf("ALLOWANCE_HOSTED=%s: %s was read before the hosted refusal", hosted, k)
			}
		}
	}
}

// ADR 0089 lets the runner start on any self-hosted gateway: the environment name no longer refuses it.
func TestLLM_RunsOutsideLocal(t *testing.T) {
	calls := stubModel(t)
	gw := fakeGateway(t)
	for _, e := range []string{"production", "", "local"} {
		err := run(context.Background(), []string{"--brain=llm", "--gateway=" + gw}, llmEnv("ALLOWANCE_ENV", e), io.Discard)
		if !errors.Is(err, errStub) {
			t.Errorf("ALLOWANCE_ENV=%q: err = %v, want the run to reach the model", e, err)
		}
	}
	if len(*calls) != 3 {
		t.Errorf("the model was built %d times, want 3", len(*calls))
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
	gw := fakeGateway(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid key `+secret+`"}}`)
	}))
	defer provider.Close()

	old := newModel
	newModel = func(_, _ string, key brain.Secret, model string, maxTokens int64) brain.Model {
		return brain.NewAnthropic(key, model, maxTokens, option.WithBaseURL(provider.URL), option.WithMaxRetries(0))
	}
	defer func() { newModel = old }()

	var out bytes.Buffer
	err := run(context.Background(), []string{"--brain=llm", "--gateway=" + gw}, llmEnv("ALLOWANCE_MODEL_API_KEY", secret), &out)
	if !errors.Is(err, brain.ErrKeyRejected) {
		t.Fatalf("err = %v, want ErrKeyRejected", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(out.String(), secret) {
		t.Errorf("the key leaked: err = %v, out = %s", err, &out)
	}
}

// fakeGateway answers the claim with a running task capped at $0.50 and serves an MCP endpoint with no tools.
func fakeGateway(t *testing.T) string {
	t.Helper()
	gateway := http.NewServeMux()
	gateway.HandleFunc("POST /runner/tasks/claim", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"0197d0a8-0000-7000-8000-000000000001","prompt":"p","status":"running","max_seconds":30,"max_cost":"0.50"}`)
	})
	mcpSrv := sdk.NewServer(&sdk.Implementation{Name: "allowance", Version: "v1"}, nil)
	gateway.Handle("/mcp", sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return mcpSrv }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	gw := httptest.NewServer(gateway)
	t.Cleanup(gw.Close)
	return gw.URL
}

var errStub = errors.New("the stub model was asked for a turn")

type modelArgs struct {
	provider, base string
	key            brain.Secret
	model          string
}

type stub struct{}

func (stub) Turn(context.Context, []brain.Message, []brain.Tool) (brain.Reply, brain.Usage, error) {
	return brain.Reply{}, brain.Usage{}, errStub
}

// stubModel replaces newModel with one that records how it was built and fails its first turn with errStub, so a
// run that passes every check ends with errStub, and a refused one never builds a model.
func stubModel(t *testing.T) *[]modelArgs {
	t.Helper()
	var calls []modelArgs
	old := newModel
	newModel = func(provider, base string, key brain.Secret, model string, _ int64) brain.Model {
		calls = append(calls, modelArgs{provider, base, key, model})
		return stub{}
	}
	t.Cleanup(func() { newModel = old })
	return &calls
}

func runLLMWith(gw string, getenv func(string) string, args ...string) error {
	return run(context.Background(), append([]string{"--brain=llm", "--gateway=" + gw}, args...), getenv, io.Discard)
}

func TestLLM_OperatorPriceReplacesTheTable(t *testing.T) {
	calls := stubModel(t)
	gw := fakeGateway(t)
	// The table prices this model well under the $0.50 cap; at $1000 per million tokens one turn's worst case passes it.
	err := runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_INPUT_PRICE", "1000", "ALLOWANCE_MODEL_OUTPUT_PRICE", "1000"), "--model=claude-sonnet-5-5")
	if !errors.Is(err, brain.ErrCostCap) || len(*calls) != 1 {
		t.Errorf("err = %v, want ErrCostCap before any turn", err)
	}
	// A model the table does not know runs with a set price, on a remote address too.
	err = runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", "https://models.example.com/v1",
		"ALLOWANCE_MODEL_INPUT_PRICE", "2.50", "ALLOWANCE_MODEL_OUTPUT_PRICE", "10"), "--model=gpt-test")
	if !errors.Is(err, errStub) {
		t.Errorf("an operator-priced model: err = %v, want the run to reach the model", err)
	}
}

func TestLLM_UnpricedModelRefused_UnlessLoopback(t *testing.T) {
	calls := stubModel(t)
	gw := fakeGateway(t)
	refused := map[string]func(string) string{
		"openai on a remote address": llmEnv("ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", "https://models.example.com/v1"),
		"anthropic":                  llmEnv(),
	}
	for name, e := range refused {
		if err := runLLMWith(gw, e, "--model=nobody-1"); err == nil || !strings.Contains(err.Error(), "no price") || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_INPUT_PRICE") {
			t.Errorf("%s: err = %v, want an unpriced-model refusal naming the price settings", name, err)
		}
	}
	// The loopback rules are the openai provider's: a base URL with anthropic is refused, not ignored.
	err := runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_BASE_URL", "http://127.0.0.1:11434/v1"), "--model=nobody-1")
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_BASE_URL") {
		t.Errorf("anthropic with a base URL: err = %v, want a refusal naming ALLOWANCE_MODEL_BASE_URL", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("a model was built for a refused run: %+v", *calls)
	}
	err = runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", "http://127.0.0.1:11434/v1"), "--model=nobody-1")
	if !errors.Is(err, errStub) {
		t.Errorf("an unpriced model on a loopback address: err = %v, want the run to reach the model", err)
	}
}

func TestLLM_OpenAINeedsABaseURL(t *testing.T) {
	stubModel(t)
	gw := fakeGateway(t)
	err := runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_INPUT_PRICE", "1", "ALLOWANCE_MODEL_OUTPUT_PRICE", "1"))
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_BASE_URL") {
		t.Errorf("err = %v, want a refusal naming ALLOWANCE_MODEL_BASE_URL", err)
	}
	err = runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_PROVIDER", "gemini"))
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_PROVIDER") {
		t.Errorf("an unknown provider: err = %v, want a refusal naming ALLOWANCE_MODEL_PROVIDER", err)
	}
}

func TestLLM_HTTPBaseURLOnlyForLoopback(t *testing.T) {
	calls := stubModel(t)
	gw := fakeGateway(t)
	openai := func(base string) func(string) string {
		return llmEnv("ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", base, "ALLOWANCE_MODEL_INPUT_PRICE", "1", "ALLOWANCE_MODEL_OUTPUT_PRICE", "1")
	}
	for _, base := range []string{
		"http://models.example.com/v1", "http://localhost.evil.com/v1", "http://127.0.0.1.nip.io/v1", "http://127.0.0.1@evil.com/v1",
		"http://user:hunter2@evil.com/v1", "ftp://localhost/v1", "localhost:11434", "https:///v1", "http://0.0.0.0/v1", "http://10.0.0.5/v1",
		"https://models.example.com/v1?evil=1", "https://models.example.com/v1#evil", "https://user:hunter2@models.example.com/v1",
	} {
		err := runLLMWith(gw, openai(base))
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_BASE_URL") || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "evil") {
			t.Errorf("%s: err = %v, want a refusal that names the setting and not its value", base, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("a model was built for a refused base URL: %+v", *calls)
	}
	for _, base := range []string{"http://localhost:11434/v1", "http://127.0.0.1/v1", "http://127.8.0.1:8000", "http://[::1]:8000/v1", "https://models.example.com/v1"} {
		if err := runLLMWith(gw, openai(base)); !errors.Is(err, errStub) {
			t.Errorf("%s: err = %v, want the run to reach the model", base, err)
		}
	}
	if got := (*calls)[0]; got.provider != "openai" || got.base != "http://localhost:11434/v1" {
		t.Errorf("newModel got %+v, want the openai provider and the base URL", got)
	}
}

func TestLLM_PricesBothOrNeither(t *testing.T) {
	stubModel(t)
	gw := fakeGateway(t)
	for name, kv := range map[string][]string{
		"input only":     {"ALLOWANCE_MODEL_INPUT_PRICE", "2"},
		"output only":    {"ALLOWANCE_MODEL_OUTPUT_PRICE", "10"},
		"not a decimal":  {"ALLOWANCE_MODEL_INPUT_PRICE", "2", "ALLOWANCE_MODEL_OUTPUT_PRICE", "$10"},
		"negative":       {"ALLOWANCE_MODEL_INPUT_PRICE", "-2", "ALLOWANCE_MODEL_OUTPUT_PRICE", "10"},
		"past the bound": {"ALLOWANCE_MODEL_INPUT_PRICE", "2", "ALLOWANCE_MODEL_OUTPUT_PRICE", "10000.01"},
		"seven decimals": {"ALLOWANCE_MODEL_INPUT_PRICE", "2.0000001", "ALLOWANCE_MODEL_OUTPUT_PRICE", "10"},
	} {
		err := runLLMWith(gw, llmEnv(kv...))
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_INPUT_PRICE and ALLOWANCE_MODEL_OUTPUT_PRICE") {
			t.Errorf("%s: err = %v, want a refusal naming both price settings", name, err)
		}
	}
}

func TestLLM_KeyOptionalForLoopback(t *testing.T) {
	calls := stubModel(t)
	gw := fakeGateway(t)
	err := runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_API_KEY", "", "ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", "http://localhost:11434/v1"), "--model=llama-local")
	if !errors.Is(err, errStub) || len(*calls) != 1 || (*calls)[0].key != "" {
		t.Errorf("err = %v, calls = %+v, want a run with no key", err, *calls)
	}
	err = runLLMWith(gw, llmEnv("ALLOWANCE_MODEL_API_KEY", "", "ALLOWANCE_MODEL_PROVIDER", "openai", "ALLOWANCE_MODEL_BASE_URL", "https://models.example.com/v1",
		"ALLOWANCE_MODEL_INPUT_PRICE", "1", "ALLOWANCE_MODEL_OUTPUT_PRICE", "1"))
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_MODEL_API_KEY") {
		t.Errorf("a remote address without a key: err = %v, want a refusal naming ALLOWANCE_MODEL_API_KEY", err)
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
