package api

import "net/http"

// The reserved routes answer 501 with a body. They are not the generated Unimplemented type, which answers with none.
func notImplemented(w http.ResponseWriter) {
	writeError(w, http.StatusNotImplemented, reasonNotImplemented)
}

func (*server) CreateAgent(w http.ResponseWriter, _ *http.Request, _ CreateAgentParams) {
	notImplemented(w)
}
func (*server) ListAgents(w http.ResponseWriter, _ *http.Request)     { notImplemented(w) }
func (*server) GetAgent(w http.ResponseWriter, _ *http.Request, _ Id) { notImplemented(w) }
func (*server) UpdateAgent(w http.ResponseWriter, _ *http.Request, _ Id, _ UpdateAgentParams) {
	notImplemented(w)
}
func (*server) CloseAgent(w http.ResponseWriter, _ *http.Request, _ Id, _ CloseAgentParams) {
	notImplemented(w)
}
func (*server) RotateAgentKey(w http.ResponseWriter, _ *http.Request, _ Id, _ RotateAgentKeyParams) {
	notImplemented(w)
}
func (*server) ListAgentPurchases(w http.ResponseWriter, _ *http.Request, _ Id) { notImplemented(w) }
func (*server) GetPurchase(w http.ResponseWriter, _ *http.Request, _ Id)        { notImplemented(w) }
