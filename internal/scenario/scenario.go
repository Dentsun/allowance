// Package scenario reads scenario files and runs them as an agent would: provision agents, then make MCP tool
// calls and compare each result with what the file expects. The end-to-end suite and `make demo` share it.
package scenario

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

// Tools a step may call.
var tools = []string{"get_budget", "pay_x402", "list_purchases"}

// Scenario is one scenario file.
type Scenario struct {
	Name        string  `yaml:"name"`
	Description string  `yaml:"description"`
	Agents      []Agent `yaml:"agents"`
	Steps       []Step  `yaml:"steps"`
}

// Agent is an agent the harness creates before the first step. Amounts are strings, which the YAML library keeps
// as written; in a free-form map (args, expectations) it would turn an unquoted 1.50 into a float, so Parse refuses one.
type Agent struct {
	ID    string `yaml:"id"`
	Rules Rules  `yaml:"rules"`
	// Fund is minted to the agent's wallet. Empty means an empty wallet.
	Fund   string `yaml:"fund"`
	Frozen bool   `yaml:"frozen"`
	// ExpiresIn sets the agent's expiry that long after it is created (a Go duration such as 3s).
	ExpiresIn string `yaml:"expires_in"`
}

// Rules are the owner's rules for an agent.
type Rules struct {
	PerPurchase    string   `yaml:"per_purchase"`
	Daily          string   `yaml:"daily"`
	AnySeller      bool     `yaml:"any_seller"`
	AllowedSellers []string `yaml:"allowed_sellers"`
}

// Step is one thing the harness does. Exactly one of Tool, Fault and Wait is set.
type Step struct {
	// Agent names who makes the call; it defaults to the first agent.
	Agent string         `yaml:"agent"`
	Tool  string         `yaml:"tool"`
	Args  map[string]any `yaml:"args"`
	// Times repeats the same call, one after the other or, with Parallel, all at once. Every reply must then be
	// the same as the first.
	Times    int            `yaml:"times"`
	Parallel bool           `yaml:"parallel"`
	Expect   map[string]any `yaml:"expect"`
	Fault    *Fault         `yaml:"fault"`
	Wait     string         `yaml:"wait"`
}

// Fault pauses or resumes a Compose service, which stands in for an outage.
type Fault struct {
	Pause   string `yaml:"pause"`
	Unpause string `yaml:"unpause"`
}

// Parse reads and checks a scenario file.
func Parse(data []byte) (*Scenario, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var sc Scenario
	if err := dec.Decode(&sc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("scenario: %w", err)
	}
	if len(sc.Agents) == 0 {
		return nil, errors.New("scenario: at least one agent is needed")
	}
	ids := map[string]bool{}
	for _, a := range sc.Agents {
		if a.ID == "" || ids[a.ID] {
			return nil, fmt.Errorf("scenario: agent id %q is empty or repeated", a.ID)
		}
		ids[a.ID] = true
		if a.ExpiresIn != "" {
			if _, err := time.ParseDuration(a.ExpiresIn); err != nil {
				return nil, fmt.Errorf("scenario: agent %s: expires_in: %w", a.ID, err)
			}
		}
	}
	for i, s := range sc.Steps {
		if err := s.check(ids); err != nil {
			return nil, fmt.Errorf("scenario: step %d: %w", i+1, err)
		}
	}
	return &sc, nil
}

func (s Step) check(ids map[string]bool) error {
	set := 0
	for _, b := range []bool{s.Tool != "", s.Fault != nil, s.Wait != ""} {
		if b {
			set++
		}
	}
	if set != 1 {
		return errors.New("set exactly one of tool, fault and wait")
	}
	if s.Agent != "" && !ids[s.Agent] {
		return fmt.Errorf("agent %q is not declared", s.Agent)
	}
	switch {
	case s.Wait != "":
		if _, err := time.ParseDuration(s.Wait); err != nil {
			return fmt.Errorf("wait: %w", err)
		}
	case s.Fault != nil:
		if (s.Fault.Pause == "") == (s.Fault.Unpause == "") {
			return errors.New("fault needs one of pause and unpause")
		}
	case !slices.Contains(tools, s.Tool):
		return fmt.Errorf("unknown tool %q", s.Tool)
	}
	if s.Parallel && s.Times < 2 {
		return errors.New("parallel needs times of 2 or more")
	}
	// A float anywhere would carry a rounded amount into a payment or an expectation.
	return noFloats(s.Args, s.Expect)
}

func noFloats(values ...any) error {
	for _, v := range values {
		switch v := v.(type) {
		case float64:
			return errors.New("a number with a decimal point: quote amounts as strings")
		case map[string]any:
			for _, e := range v {
				if err := noFloats(e); err != nil {
					return err
				}
			}
		case []any:
			if err := noFloats(v...); err != nil {
				return err
			}
		}
	}
	return nil
}
