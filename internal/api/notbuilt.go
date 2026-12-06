package api

import "net/http"

// The reserved routes answer 501 with a body. They are not the generated Unimplemented type, which answers with none.
func notImplemented(w http.ResponseWriter) {
	writeError(w, http.StatusNotImplemented, reasonNotImplemented)
}

func (*server) ListAgentPurchases(w http.ResponseWriter, _ *http.Request, _ Id) { notImplemented(w) }
func (*server) GetPurchase(w http.ResponseWriter, _ *http.Request, _ Id)        { notImplemented(w) }
