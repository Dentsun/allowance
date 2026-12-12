package agents

import "testing"

func TestConnectCommand(t *testing.T) {
	got := ConnectCommand("http://127.0.0.1:8081/mcp", "alw_test")
	want := `claude mcp add --transport http allowance http://127.0.0.1:8081/mcp --header "Authorization: Bearer alw_test"`
	if got != want {
		t.Errorf("ConnectCommand = %q, want %q", got, want)
	}
}
