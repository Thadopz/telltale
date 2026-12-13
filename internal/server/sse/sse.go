package sse

import (
	"fmt"
	"strings"
	"time"

	"github.com/gogf/gf/v2/net/ghttp"
	"github.com/gogf/gf/v2/util/guid"
)

// Client represents one SSE connection.
type Client struct {
	request *ghttp.Request
}

// Open initializes an SSE response and sends the connection event.
func Open(r *ghttp.Request) *Client {
	r.Response.Header().Set("Content-Type", "text/event-stream")
	r.Response.Header().Set("Cache-Control", "no-cache")
	r.Response.Header().Set("Connection", "keep-alive")

	clientID := r.Get("client_id", guid.S()).String()
	client := &Client{request: r}
	client.Send("connected", fmt.Sprintf(`{"status":"connected","client_id":"%s"}`, clientID))
	return client
}

func (c *Client) Send(eventType, data string) {
	msg := formatEvent(eventType, data)
	c.request.Response.Writefln("%s", msg)
	c.request.Response.Flush()
}

func formatEvent(eventType, data string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("id: %d\n", time.Now().UnixNano()))
	b.WriteString("event: ")
	b.WriteString(sanitizeEventType(eventType))
	b.WriteString("\n")

	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(data, "\r", "\n")
	for line := range strings.SplitSeq(data, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}

func sanitizeEventType(eventType string) string {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return "message"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r
		case r >= 'A' && r <= 'Z':
			return r
		case r >= '0' && r <= '9':
			return r
		case r == '_' || r == '-':
			return r
		default:
			return -1
		}
	}, eventType)
}
