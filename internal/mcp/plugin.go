package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
)

// Plugin implements react.Plugin and react.Closer, connecting configured MCP servers
// and registering their tools into a gosolu/react Agent.
type Plugin struct {
	servers map[string]config.MCPServerConfig
	clients []*Client
}

// NewPlugin creates an MCP Plugin for gosolu/react.
func NewPlugin(servers map[string]config.MCPServerConfig) *Plugin {
	return &Plugin{servers: servers}
}

// Name implements react.Plugin.
func (p *Plugin) Name() string {
	return "mcp"
}

// ConnectedTool wraps a react.Tool discovered from an MCP server along with metadata.
type ConnectedTool struct {
	Server       string
	OriginalName string
	OutputSchema json.RawMessage
	Tool         react.Tool
}

// ConnectTools connects all configured MCP servers and returns their tools and clients
// in deterministic UTF-8 order so model-visible tool catalogs stay byte-identical.
func ConnectTools(ctx context.Context, servers map[string]config.MCPServerConfig) ([]ConnectedTool, []*Client, error) {
	serverNames := make([]string, 0, len(servers))
	for srvName := range servers {
		serverNames = append(serverNames, srvName)
	}
	slices.Sort(serverNames)

	var clients []*Client
	var connected []ConnectedTool

	for _, srvName := range serverNames {
		srvCfg := servers[srvName]
		if strings.TrimSpace(srvCfg.Command) == "" && strings.TrimSpace(srvCfg.URL) == "" {
			continue
		}
		client, err := Connect(ctx, srvName, srvCfg)
		if err != nil {
			slog.WarnContext(ctx, "failed to connect MCP server", "server", srvName, "error", err)
			continue
		}
		clients = append(clients, client)

		tools, err := client.ListTools(ctx)
		if err != nil {
			slog.WarnContext(ctx, "failed to list tools from MCP server", "server", srvName, "error", err)
			continue
		}
		slices.SortFunc(tools, func(a, b ToolDef) int {
			return cmp.Compare(a.Name, b.Name)
		})
		for _, td := range tools {
			c := client
			origName := td.Name
			qualifiedName := fmt.Sprintf("mcp__%s__%s", sanitizeName(srvName), sanitizeName(origName))
			schema := td.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			spec := react.ToolSpec{
				Name:        qualifiedName,
				Description: fmt.Sprintf("[MCP:%s] %s", srvName, td.Description),
				InputSchema: schema,
			}
			tool := react.NewRawTool(spec, func(callCtx context.Context, args json.RawMessage) (react.ToolResult, error) {
				res, err := c.CallToolDetailed(callCtx, origName, args)
				if err != nil {
					slog.ErrorContext(callCtx, "MCP tool execution error", "tool", qualifiedName, "error", err)
					return react.ErrorResult(err.Error()), nil
				}
				if res.IsError {
					slog.ErrorContext(callCtx, "MCP tool reported error", "tool", qualifiedName, "error", res.Text)
					outRes := react.ErrorResult(res.Text)
					if res.HasStructured {
						outRes.Meta = map[string]any{"codemode_value": res.Structured}
					}
					return outRes, nil
				}
				outRes := react.TextResult(res.Text)
				if res.HasStructured {
					outRes.Meta = map[string]any{"codemode_value": res.Structured}
				}
				return outRes, nil
			})
			connected = append(connected, ConnectedTool{
				Server:       srvName,
				OriginalName: origName,
				OutputSchema: td.OutputSchema,
				Tool:         tool,
			})
		}
	}
	return connected, clients, nil
}

// Init implements react.Plugin.
// Servers and their tools are registered in deterministic UTF-8 order so the
// model-visible tool schema prefix stays byte-identical across restarts.
func (p *Plugin) Init(ctx context.Context, r react.Registrar) error {
	connected, clients, err := ConnectTools(ctx, p.servers)
	if err != nil {
		return err
	}
	p.clients = append(p.clients, clients...)
	for _, ct := range connected {
		if err := r.AddTool(ct.Tool); err != nil {
			slog.WarnContext(ctx, "failed to register MCP tool", "tool", ct.Tool.Spec().Name, "error", err)
		}
	}
	return nil
}

// Close implements react.Closer.
func (p *Plugin) Close() error {
	for _, c := range p.clients {
		_ = c.Close()
	}
	p.clients = nil
	return nil
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
