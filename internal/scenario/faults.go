package scenario

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Faults stands in for an outage by freezing a service of the local stack.
type Faults interface {
	Pause(ctx context.Context, service string) error
	Unpause(ctx context.Context, service string) error
}

// ComposeFaults pauses and unpauses services of a Compose file with the docker CLI. A paused container keeps its
// state, which is why it is used for the chain: stopping Anvil would lose the token.
type ComposeFaults struct{ File string }

// Pause freezes the service.
func (c ComposeFaults) Pause(ctx context.Context, service string) error {
	return c.run(ctx, "pause", service)
}

// Unpause resumes the service.
func (c ComposeFaults) Unpause(ctx context.Context, service string) error {
	return c.run(ctx, "unpause", service)
}

// Logs returns everything a service has logged since the stack came up, for the secret scan.
func (c ComposeFaults) Logs(ctx context.Context, service string) (string, error) {
	out, err := c.compose(ctx, "logs", "--no-color", "--no-log-prefix", service)
	return string(out), err
}

func (c ComposeFaults) run(ctx context.Context, verb, service string) error {
	_, err := c.compose(ctx, verb, service)
	return err
}

func (c ComposeFaults) compose(ctx context.Context, verb string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "docker", append([]string{"compose", "-f", c.File, verb}, args...)...).CombinedOutput() //nolint:gosec // the compose file is the operator's own setting and the service comes from a scenario file they chose to run
	if err != nil {
		return nil, fmt.Errorf("docker compose %s %s: %w: %s", verb, strings.Join(args, " "), err, out)
	}
	return out, nil
}
