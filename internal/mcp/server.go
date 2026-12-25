package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"tokensave/internal/app"
	"tokensave/internal/store"
)

// Env carries the project/session context for tool calls.
type Env struct {
	Project string
	Root    string
	Agent   string
	Session string
}

// Server speaks MCP (JSON-RPC 2.0) over stdio.
type Server struct {
	St     *store.Store
	Env    Env
	In     io.Reader
	Out    io.Writer
	mu     sync.Mutex
	client string
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

func (s *Server) write(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Out.Write(append(b, '\n'))
}

func (s *Server) result(id json.RawMessage, result any) {
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *Server) fail(id json.RawMessage, code int, msg string) {
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

// Serve runs the MCP stdio loop until EOF.
func (s *Server) Serve() error {
	if s.In == nil {
		s.In = os.Stdin
	}
	if s.Out == nil {
		s.Out = os.Stdout
	}
	r := bufio.NewReaderSize(s.In, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			// Support Content-Length framed messages too.
			if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
				n, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(trimmed, ":", 2)[1]))
				for {
					h, herr := r.ReadString('\n')
					if herr != nil || strings.TrimSpace(h) == "" {
						break
					}
				}
				if n > 0 {
					buf := make([]byte, n)
					if _, rerr := io.ReadFull(r, buf); rerr == nil {
						s.handle(buf)
					}
				}
			} else if json.Valid([]byte(trimmed)) {
				s.handle([]byte(trimmed))
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handle(raw []byte) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		s.fail(nil, -32700, "parse error: "+err.Error())
		return
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ClientInfo.Name != "" {
			s.client = p.ClientInfo.Name
		}
		s.result(req.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{"name": "tokensave", "version": app.Version},
		})
	case "notifications/initialized", "initialized":
		// notification: no response
	case "ping":
		s.result(req.ID, map[string]any{})
	case "tools/list":
		s.result(req.ID, map[string]any{"tools": toolList})
	case "tools/call":
		var p toolCallParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.fail(req.ID, -32602, "bad params: "+err.Error())
			return
		}
		text, isErr := CallTool(s.St, s.Env, p.Name, p.Arguments)
		res := map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
		}
		if isErr {
			res["isError"] = true
		}
		s.result(req.ID, res)
	default:
		if len(req.ID) > 0 && string(req.ID) != "null" {
			s.fail(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		}
	}
}
