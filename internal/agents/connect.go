package agents

// ConnectCommand is the Claude Code command that adds the gateway's MCP endpoint with the agent's key.
func ConnectCommand(mcpURL, key string) string {
	return `claude mcp add --transport http allowance ` + mcpURL + ` --header "Authorization: Bearer ` + key + `"`
}
