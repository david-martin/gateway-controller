// The offline smoke test runs this fixture in the gateway's Docker network namespace.
package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	protocolVersion = "2026-07-28"
	rpcVersion      = "2.0"
	gatewayURL      = "http://127.0.0.1:8080/mcp"
	observerURL     = "http://127.0.0.1:18080/receipts"
	listMethod      = "tools/list"
	callMethod      = "tools/call"
	warmScenario    = "warm"
	maxBodyBytes    = 1 << 20
	headerTimeout   = 2 * time.Second
	requestTimeout  = 8 * time.Second
	firstCallID     = 2 // ID 1 is reserved for priming the catalog.
)

type backend struct {
	id, port, publicTool, tool, key, arg, value, subject string
}

// The keys are public fixture sentinels. Declare the expected values here so
// an incorrect controller mapping cannot also change the backend expectation.
var (
	knowledge = backend{"knowledge-base", "18081", "knowledge_search", "search", "knowledge-call-fixture", "query", "service desk runbook", "knowledge-user"}
	tickets   = backend{"service-desk", "18082", "tickets_escalate", "escalate", "tickets-call-fixture", "ticket_id", "INC-159", "tickets-user"}
	scenarios = []scenario{
		{"invalid", knowledge, "", http.StatusUnauthorized, 0},
		{"deny-knowledge", knowledge, tickets.subject, http.StatusOK, -32001},
		{"deny-tickets", tickets, knowledge.subject, http.StatusOK, -32001},
		{"allow-knowledge", knowledge, knowledge.subject, http.StatusOK, 0},
		{"allow-tickets", tickets, tickets.subject, http.StatusOK, 0},
	}
)

type scenario struct {
	name      string
	backend   backend
	subject   string
	status    int
	errorCode int
}

type rpcParams struct {
	Name string            `json:"name,omitempty"`
	Args map[string]string `json:"arguments,omitempty"`
	Meta map[string]any    `json:"_meta,omitempty"`
}

type rpcRequest struct {
	Version string    `json:"jsonrpc"`
	ID      int       `json:"id"`
	Method  string    `json:"method"`
	Params  rpcParams `json:"params"`
}

type rpcResponse struct {
	ID     int `json:"id"`
	Result *struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Code int `json:"code"`
	} `json:"error"`
}

type receipt struct {
	Backend, Method, Tool string
	Args                  map[string]string
	HasCredential         bool
	OnlyBackendCredential bool
}

type observer struct {
	mu       sync.Mutex
	receipts []receipt
}

func (o *observer) add(r receipt) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.receipts = append(o.receipts, r)
}

func (o *observer) report(w http.ResponseWriter, _ *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, o.receipts)
}

func main() {
	var err error
	switch {
	case len(os.Args) == 2 && os.Args[1] == "serve":
		err = serve()
	case len(os.Args) == 4 && os.Args[1] == "probe":
		err = probe(os.Args[2], os.Args[3])
	default:
		err = fmt.Errorf("usage: mcp-fixture serve | probe AUDIENCE SCENARIO")
	}
	if err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	records := new(observer)
	for _, b := range []backend{knowledge, tickets} {
		listener, err := net.Listen("tcp", "127.0.0.1:"+b.port)
		if err != nil {
			return err
		}
		server := &http.Server{Handler: toolServer(b, records), ReadHeaderTimeout: headerTimeout}
		go func() { log.Fatal(server.Serve(listener)) }()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /receipts", records.report)
	server := &http.Server{Addr: "127.0.0.1:18080", Handler: mux, ReadHeaderTimeout: headerTimeout}
	return server.ListenAndServe()
}

func toolServer(target backend, records *observer) http.HandlerFunc {
	return func(reply http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params rpcParams       `json:"params"`
		}
		parseErr := json.NewDecoder(http.MaxBytesReader(reply, r.Body, maxBodyBytes)).Decode(&req)
		auth := r.Header.Values("Authorization")
		legacyKey := len(r.Header.Values("X-Tool-Call-Key")) > 0
		event := receipt{
			Backend: target.id, Method: req.Method, Tool: req.Params.Name, Args: req.Params.Args,
			HasCredential:         len(auth) > 0 || legacyKey,
			OnlyBackendCredential: len(auth) == 1 && auth[0] == "Bearer "+target.key && !legacyKey,
		}
		// A misrouted or rejected call must still be visible to the probe.
		records.add(event)
		if parseErr != nil || r.Method != http.MethodPost || r.URL.Path != "/mcp" {
			http.Error(reply, "unexpected request", http.StatusBadRequest)
			return
		}
		result := map[string]any{"resultType": "complete"}
		switch req.Method {
		case listMethod:
			if event.HasCredential {
				http.Error(reply, "discovery received a credential", http.StatusUnauthorized)
				return
			}
			result["cacheScope"], result["ttlMs"] = "public", 300000
			result["tools"] = []map[string]any{{"name": target.tool, "inputSchema": map[string]string{"type": "object"}}}
		case callMethod:
			if !event.OnlyBackendCredential || event.Tool != target.tool {
				http.Error(reply, "unexpected tool or credential", http.StatusUnauthorized)
				return
			}
			result["content"] = []map[string]string{{"type": "text", "text": target.id}}
		default:
			http.Error(reply, "unexpected MCP method", http.StatusBadRequest)
			return
		}
		reply.Header().Set("Content-Type", "application/json")
		writeJSON(reply, map[string]any{"jsonrpc": rpcVersion, "id": req.ID, "result": result})
	}
}

func writeJSON(dst io.Writer, value any) {
	if err := json.NewEncoder(dst).Encode(value); err != nil {
		log.Print("fixture could not send its response")
	}
}

func closeBody(body io.Closer) {
	if err := body.Close(); err != nil {
		log.Print("fixture could not close the response body")
	}
}

func probe(audience, name string) error {
	key, err := readFixtureKey()
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: requestTimeout}
	before, err := observed(client)
	if err != nil {
		return err
	}
	cursor := len(before)
	if name == warmScenario {
		cursor, err = prime(client, key, audience, cursor)
		if err != nil {
			return err
		}
	}
	warmMisses := 0
	for i, c := range scenarios {
		if name != warmScenario && name != c.name {
			continue
		}
		response, err := clientRequest(client, key, audience, c.subject, rpcRequest{
			Version: rpcVersion, ID: i + firstCallID, Method: callMethod,
			Params: rpcParams{Name: c.backend.publicTool, Args: map[string]string{c.backend.arg: c.backend.value}},
		}, c.status)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if c.errorCode != 0 && (response.Error == nil || response.Error.Code != c.errorCode || response.Result != nil) {
			return fmt.Errorf("%s: expected CEL denial (JSON-RPC %d)", c.name, c.errorCode)
		}
		if c.subject != "" && c.errorCode == 0 && (response.Error != nil || response.Result == nil ||
			len(response.Result.Content) != 1 || response.Result.Content[0].Text != c.backend.id) {
			return fmt.Errorf("%s: expected a result from %s", c.name, c.backend.id)
		}
		after, err := observed(client)
		if err != nil {
			return err
		}
		rediscovered, err := checkReceipts(after[cursor:], c, name == warmScenario)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		cursor = len(after)
		cache := "cold"
		if name == warmScenario {
			cache = "warm"
		}
		if rediscovered && name == warmScenario {
			warmMisses++
			fmt.Printf("%s/warm/%s: authorization and tool-call receipts passed; discovery repeated\n", audience, c.name)
		} else {
			fmt.Printf("%s/%s/%s passed\n", audience, cache, c.name)
		}
		if name != warmScenario {
			return nil
		}
	}
	if name != warmScenario {
		return fmt.Errorf("unknown scenario %q", name)
	}
	if warmMisses != 0 {
		return fmt.Errorf("%d requests rediscovered tools after priming the cache", warmMisses)
	}
	return nil
}

func prime(client *http.Client, key *rsa.PrivateKey, audience string, cursor int) (int, error) {
	response, err := clientRequest(client, key, audience, knowledge.subject, rpcRequest{Version: rpcVersion, ID: 1, Method: listMethod}, http.StatusOK)
	if err != nil {
		return 0, err
	}
	if response.Result == nil || len(response.Result.Tools) != 2 {
		return 0, fmt.Errorf("tools/list did not return two tools")
	}
	names := []string{response.Result.Tools[0].Name, response.Result.Tools[1].Name}
	if !slices.Contains(names, knowledge.publicTool) || !slices.Contains(names, tickets.publicTool) {
		return 0, fmt.Errorf("tools/list did not return both prefixed tools")
	}
	after, err := observed(client)
	if err != nil {
		return 0, err
	}
	events := after[cursor:]
	if len(events) != 2 || events[0].Backend == events[1].Backend {
		return 0, fmt.Errorf("expected discovery from both backends: %+v", events)
	}
	for _, event := range events {
		if event.Method != listMethod || event.HasCredential {
			return 0, fmt.Errorf("unexpected priming receipt: %+v", event)
		}
	}
	return len(after), nil
}

func checkReceipts(events []receipt, c scenario, warm bool) (rediscovered bool, err error) {
	wantCall := c.subject != "" && c.errorCode == 0
	called, discovered := false, false
	for _, event := range events {
		switch event.Method {
		case listMethod:
			if c.subject == "" || event.HasCredential || called {
				return false, fmt.Errorf("unexpected discovery receipt: %+v", event)
			}
			rediscovered = true
			discovered = discovered || event.Backend == c.backend.id
		case callMethod:
			if !wantCall || called || event.Backend != c.backend.id || event.Tool != c.backend.tool ||
				!event.OnlyBackendCredential || len(event.Args) != 1 || event.Args[c.backend.arg] != c.backend.value {
				return false, fmt.Errorf("unexpected tool-call receipt: %+v", event)
			}
			called = true
		default:
			return false, fmt.Errorf("unexpected backend receipt: %+v", event)
		}
	}
	if called != wantCall || (c.subject != "" && !warm && !discovered) {
		return false, fmt.Errorf("unexpected backend receipts: %+v", events)
	}
	return rediscovered, nil
}

func observed(client *http.Client) ([]receipt, error) {
	res, err := client.Get(observerURL)
	if err != nil {
		return nil, err
	}
	defer closeBody(res.Body)
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("receipt observer returned HTTP %d", res.StatusCode)
	}
	var events []receipt
	err = json.NewDecoder(res.Body).Decode(&events)
	return events, err
}

func clientRequest(client *http.Client, key *rsa.PrivateKey, audience, subject string, msg rpcRequest, wantStatus int) (rpcResponse, error) {
	var response rpcResponse
	msg.Params.Meta = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    protocolVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "prototype", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return response, err
	}
	token := "invalid"
	if subject != "" {
		token, err = fixtureToken(key, audience, subject)
		if err != nil {
			return response, err
		}
	}
	req, err := http.NewRequest(http.MethodPost, gatewayURL, bytes.NewReader(body))
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	req.Header.Set("Mcp-Method", msg.Method)
	if msg.Params.Name != "" {
		req.Header.Set("Mcp-Name", msg.Params.Name)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return response, err
	}
	defer closeBody(res.Body)
	if res.StatusCode != wantStatus {
		return response, fmt.Errorf("HTTP %d, want %d", res.StatusCode, wantStatus)
	}
	if wantStatus == http.StatusUnauthorized {
		return response, nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxBodyBytes)).Decode(&response); err != nil {
		return response, err
	}
	if msg.ID != response.ID {
		return response, fmt.Errorf("JSON-RPC ID %d, want %d", response.ID, msg.ID)
	}
	return response, nil
}

func fixtureToken(key *rsa.PrivateKey, audience, subject string) (string, error) {
	claims, err := json.Marshal(map[string]any{
		"iss": "https://idp.example.test/realms/it-support", "aud": audience, "sub": subject, "exp": time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString
	unsigned := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + enc(signature), nil
}

func readFixtureKey() (*rsa.PrivateKey, error) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("missing fixture RSA private key")
	}
	if block.Type == "RSA PRIVATE KEY" {
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("fixture key must be RSA")
	}
	return key, nil
}
