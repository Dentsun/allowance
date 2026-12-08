package ci_test

import (
	"os"
	"slices"
	"testing"

	"go.yaml.in/yaml/v3"
)

// dockerCondition is ADR 0066's rule: Docker suites run for release pull requests and by hand, never for a pull request into dev.
const dockerCondition = "github.base_ref == 'main' || github.event_name == 'workflow_dispatch'"

type workflow struct {
	On struct {
		PullRequest struct {
			Branches []string `yaml:"branches"`
		} `yaml:"pull_request"`
		WorkflowDispatch yaml.Node `yaml:"workflow_dispatch"`
	} `yaml:"on"`
	Jobs map[string]struct {
		If string `yaml:"if"`
	} `yaml:"jobs"`
}

func load(t *testing.T) workflow {
	t.Helper()
	b, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("ci.yml does not parse: %v", err)
	}
	return w
}

func TestCI_FastJobRunsOnDevPullRequests(t *testing.T) {
	w := load(t)
	for _, branch := range []string{"dev", "main"} {
		if !slices.Contains(w.On.PullRequest.Branches, branch) {
			t.Errorf("pull_request branches %v lack %q", w.On.PullRequest.Branches, branch)
		}
	}
	for _, job := range []string{"lint", "test"} {
		j, ok := w.Jobs[job]
		if !ok {
			t.Fatalf("no job %q", job)
		}
		if j.If != "" {
			t.Errorf("job %q has condition %q, want none so it runs for dev and main", job, j.If)
		}
	}
}

func TestCI_DockerJobsOnlyOnMainOrDispatch(t *testing.T) {
	w := load(t)
	if w.On.WorkflowDispatch.Kind == 0 {
		t.Error("workflow_dispatch trigger is missing")
	}
	for _, job := range []string{"integration", "e2e"} {
		j, ok := w.Jobs[job]
		if !ok {
			t.Fatalf("no job %q", job)
		}
		if j.If != dockerCondition {
			t.Errorf("job %q condition = %q, want %q", job, j.If, dockerCondition)
		}
	}
}
