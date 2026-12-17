// Package mcp speaks as much of the Model Context Protocol as an agent needs to
// find Balto's tools and call them.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
)

type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Schema      any    `json:"inputSchema"`
}

// MaxAnswer is how many characters an answer may have (starting value). Claude Code
// moves longer ones to a file that the agent cannot open, unless the tool says that
// it may need more than usual.
const MaxAnswer = 200_000

func (t Tool) MarshalJSON() ([]byte, error) {
	type plain Tool
	return json.Marshal(struct {
		plain
		Meta object `json:"_meta"`
	}{plain(t), object{"anthropic/maxResultSizeChars": MaxAnswer}})
}

// Handler answers one call. bad marks the answer as a refusal or an error.
type Handler func(ctx context.Context, tool string, args json.RawMessage) (text string, bad bool)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type object = map[string]any

// Serve answers requests, one at a time, until the other side hangs up.
func Serve(ctx context.Context, conn io.ReadWriter, tools []Tool, call Handler) error {
	in, out := bufio.NewReader(conn), json.NewEncoder(conn)
	for {
		line, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		var q request
		if json.Unmarshal(line, &q) != nil {
			if err := out.Encode(object{"jsonrpc": "2.0", "id": nil, "error": object{"code": -32700, "message": "not JSON"}}); err != nil {
				return err
			}
			continue
		}
		if len(q.ID) == 0 {
			continue // a notification, which wants no answer
		}
		answer := object{"jsonrpc": "2.0", "id": q.ID}
		switch q.Method {
		case "initialize":
			var p struct {
				Version string `json:"protocolVersion"`
			}
			json.Unmarshal(q.Params, &p)
			answer["result"] = object{"protocolVersion": p.Version, "capabilities": object{"tools": object{}},
				"serverInfo": object{"name": "balto", "version": "1"}}
		case "ping":
			answer["result"] = object{}
		case "tools/list":
			answer["result"] = object{"tools": tools}
		case "tools/call":
			var p struct {
				Name string          `json:"name"`
				Args json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(q.Params, &p); err != nil {
				answer["error"] = object{"code": -32602, "message": err.Error()}
				break
			}
			text, bad := call(ctx, p.Name, p.Args)
			if r := []rune(text); len(r) > MaxAnswer {
				text = string(r[:MaxAnswer-100]) + "\n... the rest was left out, because it is too long"
			}
			answer["result"] = object{"content": []object{{"type": "text", "text": text}}, "isError": bad}
		default:
			answer["error"] = object{"code": -32601, "message": "unknown method " + q.Method}
		}
		if err := out.Encode(answer); err != nil {
			return err
		}
	}
}
