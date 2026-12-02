package server

import (
	"context"
	"time"

	"github.com/brennanMKE/mailbroker/internal/broker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type CheckMailIn struct {
	SinceHours int    `json:"since_hours,omitempty" jsonschema:"how many hours back to look (default 24, max 168)"`
	UnreadOnly bool   `json:"unread_only,omitempty" jsonschema:"only report unread messages"`
	Sender     string `json:"sender,omitempty" jsonschema:"optional: narrow to one watched address or domain from list_watched_senders"`
}

type CheckMailOut struct {
	Count    int              `json:"count"`
	Messages []broker.Message `json:"messages"`
}

// NewMCP exposes the broker as MCP tools. There is deliberately no tool that
// reads bodies, sends, or changes the watch list.
func NewMCP(b *broker.Broker, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "mailbroker", Version: version}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_watched_senders",
		Description: "List the email addresses and domains MailBroker watches. Only mail from these senders can ever be reported.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, broker.Policy, error) {
		return nil, b.Policy, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "check_mail",
		Description: "Report recent Gmail messages from watched senders: sender, subject, time, unread state and a Gmail link. " +
			"Message bodies are never available.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CheckMailIn) (*mcp.CallToolResult, CheckMailOut, error) {
		msgs, err := b.Check(ctx, broker.Query{
			Since:      time.Duration(in.SinceHours) * time.Hour,
			UnreadOnly: in.UnreadOnly,
			Sender:     in.Sender,
		})
		if err != nil {
			return nil, CheckMailOut{}, err
		}
		return nil, CheckMailOut{Count: len(msgs), Messages: msgs}, nil
	})
	return s
}
