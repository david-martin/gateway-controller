package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRejectedCallIsObserved(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth []string
	}{
		{"wrong backend key", []string{"Bearer " + tickets.key}},
		{"extra caller credential", []string{"Bearer " + knowledge.key, "Bearer caller-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := new(observer)
			handler := toolServer(knowledge, records)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"runbook"}}}`,
			))
			for _, value := range tc.auth {
				req.Header.Add("Authorization", value)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized {
				t.Fatalf("backend returned HTTP %d, want %d", res.Code, http.StatusUnauthorized)
			}
			if len(records.receipts) != 1 {
				t.Fatalf("got %d receipts, want the rejected call", len(records.receipts))
			}
			got := records.receipts[0]
			if got.Backend != knowledge.id || got.Method != callMethod || got.Args["query"] != "runbook" || got.OnlyBackendCredential {
				t.Fatalf("unexpected receipt: %+v", got)
			}
		})
	}
}
