package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jmiller0/amt-kvm-console/internal/broker"
)

const mcpInstructions = `Remote console (screen, keyboard, mouse, power) for homelab nodes, through
one broker. Hosts reach their console over Intel AMT or a movable GL.iNet KVM.
Look before you act: take a screenshot first and after every input step.
Rules enforced by the server: if the owner has taken control or engaged the
emergency stop, your input and power actions are refused (HTTP 409 style
errors); do not retry around that, report it. GL.iNet KVM input needs the
owner's attach confirmation. Never type into a logged-in root console unless
the owner asked for that exact input.`

func (s *Server) mcpActor(req *mcp.CallToolRequest) broker.Actor {
	name := "mcp"
	if req != nil && req.Extra != nil && req.Extra.Header != nil {
		if n := agentNameRE.ReplaceAllString(req.Extra.Header.Get("X-Agent-Name"), ""); n != "" {
			name = n
		}
	}
	if len(name) > 40 {
		name = name[:40]
	}
	return broker.Actor{Kind: "agent", ID: name}
}

func textResult(format string, a ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}}}
}

func errResult(err error) *mcp.CallToolResult {
	r := textResult("error: %v", err)
	r.IsError = true
	return r
}

type hostArg struct {
	Host string `json:"host" jsonschema:"host name, from list_hosts"`
}

type keyArgs struct {
	Host  string `json:"host" jsonschema:"host name"`
	Key   string `json:"key" jsonschema:"named key (enter esc tab backspace space delete up down left right home end pgup pgdn f1..f12 shift ctrl alt win) or one printable character"`
	Count int    `json:"count,omitempty" jsonschema:"times to press (default 1, max 50)"`
}

type comboArgs struct {
	Host string   `json:"host" jsonschema:"host name"`
	Keys []string `json:"keys" jsonschema:"keys held together in order, e.g. [ctrl alt delete]"`
}

type typeArgs struct {
	Host string `json:"host" jsonschema:"host name"`
	Text string `json:"text" jsonschema:"printable ASCII to type; newline presses Enter"`
}

type clickArgs struct {
	Host   string `json:"host" jsonschema:"host name"`
	X      int    `json:"x" jsonschema:"x in screenshot pixels"`
	Y      int    `json:"y" jsonschema:"y in screenshot pixels"`
	Button int    `json:"button,omitempty" jsonschema:"1 left (default), 2 middle, 3 right"`
}

type powerArgs struct {
	Host    string `json:"host" jsonschema:"host name (AMT hosts only)"`
	Action  string `json:"action" jsonschema:"on, off, cycle or reset"`
	Confirm bool   `json:"confirm" jsonschema:"must be true: this changes the machine's power state"`
}

type none struct{}

func boolPtr(b bool) *bool { return &b }

func (s *Server) mcpServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "amt-kvm-console", Version: s.version}, &mcp.ServerOptions{Instructions: mcpInstructions})
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	act := &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)}

	mcp.AddTool(srv, &mcp.Tool{Name: "list_hosts", Description: "List hosts with console path (amt/glkvm/none), power state, who has control, and whether the emergency stop is on.", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, any, error) {
			st := s.b.State()
			type row struct {
				Name       string `json:"name"`
				Path       string `json:"path"`
				Power      string `json:"power,omitempty"`
				GLKVM      string `json:"glkvm,omitempty"`
				Controller string `json:"controller,omitempty"`
				Connected  bool   `json:"session_connected"`
				LastError  string `json:"session_error,omitempty"`
			}
			out := struct {
				Stopped bool  `json:"emergency_stop"`
				Hosts   []row `json:"hosts"`
			}{Stopped: st.Stopped}
			for _, h := range st.Hosts {
				r := row{Name: h.Name, Path: h.Path, Power: h.Power, GLKVM: h.GLKVM}
				if h.Controller != nil {
					r.Controller = h.Controller.Actor.String()
				}
				if h.Session != nil {
					r.Connected, r.LastError = h.Session.Connected, h.Session.LastError
				}
				out.Hosts = append(out.Hosts, r)
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			return textResult("%s", b), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "screenshot", Description: "Current screen of a host as PNG. Starts the console session if needed (AMT KVM can take ~10 s).", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, in hostArg) (*mcp.CallToolResult, any, error) {
			png, w, h, err := s.b.Screenshot(ctx, in.Host, s.mcpActor(req))
			if err != nil {
				return errResult(err), nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.ImageContent{Data: png, MIMEType: "image/png"},
				&mcp.TextContent{Text: fmt.Sprintf("%s: %dx%d", in.Host, w, h)},
			}}, nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "key", Description: "Press a key on a host, optionally several times.", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, in keyArgs) (*mcp.CallToolResult, any, error) {
			if err := s.b.Key(ctx, in.Host, s.mcpActor(req), in.Key, in.Count); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: key %s x%d", in.Host, in.Key, max(1, in.Count)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "combo", Description: "Hold keys together, e.g. [ctrl, alt, delete] or [win, r].", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, in comboArgs) (*mcp.CallToolResult, any, error) {
			if err := s.b.Combo(ctx, in.Host, s.mcpActor(req), in.Keys); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: combo %s", in.Host, strings.Join(in.Keys, "+")), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "type", Description: "Type text on a host (US layout, printable ASCII, newline = Enter).", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, in typeArgs) (*mcp.CallToolResult, any, error) {
			if err := s.b.Type(ctx, in.Host, s.mcpActor(req), in.Text); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: typed %d chars", in.Host, len(in.Text)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "click", Description: "Click at screenshot pixel coordinates.", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, in clickArgs) (*mcp.CallToolResult, any, error) {
			if in.Button == 0 {
				in.Button = 1
			}
			if err := s.b.Click(ctx, in.Host, s.mcpActor(req), in.X, in.Y, in.Button); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: clicked %d,%d", in.Host, in.X, in.Y), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "power_status", Description: "Read a host's AMT power state.", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, in hostArg) (*mcp.CallToolResult, any, error) {
			st, name, err := s.b.PowerStatus(ctx, in.Host)
			if err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: %s (%d)", in.Host, name, st), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "power", Description: "AMT power action: on, off (hard), cycle or reset. Only with the owner's approval for this action.", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, in powerArgs) (*mcp.CallToolResult, any, error) {
			if !in.Confirm {
				return errResult(errors.New("confirm must be true")), nil, nil
			}
			if err := s.b.Power(ctx, in.Host, s.mcpActor(req), in.Action); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: %s accepted", in.Host, in.Action), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "release_control", Description: "Give up control of a host when you are done, so the owner sees it free.", Annotations: &mcp.ToolAnnotations{IdempotentHint: true}},
		func(ctx context.Context, req *mcp.CallToolRequest, in hostArg) (*mcp.CallToolResult, any, error) {
			if err := s.b.ReleaseControl(in.Host, s.mcpActor(req)); err != nil {
				return errResult(err), nil, nil
			}
			return textResult("%s: released", in.Host), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "emergency_stop", Description: "Engage the emergency stop: refuses all agent input and power actions until the owner clears it. Use if something is going wrong.", Annotations: act},
		func(ctx context.Context, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, any, error) {
			s.b.Stop(s.mcpActor(req))
			return textResult("emergency stop engaged; only the owner can clear it"), nil, nil
		})
	return srv
}

// mcpHandler serves MCP over streamable HTTP, bearer token only.
func (s *Server) mcpHandler() http.Handler {
	srv := s.mcpServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.identify(r)
		if !ok || a.Owner() {
			writeErr(w, http.StatusUnauthorized, errors.New("bearer token required"))
			return
		}
		h.ServeHTTP(w, r)
	})
}
