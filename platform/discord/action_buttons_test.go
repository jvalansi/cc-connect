package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/chenhg5/cc-connect/core"
)

func TestSendWithButtons_ChannelReplyContext(t *testing.T) {
	var payloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/channels/ch-1/messages") {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		payloads = append(payloads, payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"msg-%d","channel_id":"ch-1"}`, len(payloads))
	}))
	defer server.Close()

	oldAPI, oldChannels := discordgo.EndpointAPI, discordgo.EndpointChannels
	discordgo.EndpointAPI = server.URL + "/api/v" + discordgo.APIVersion + "/"
	discordgo.EndpointChannels = discordgo.EndpointAPI + "channels/"
	defer func() { discordgo.EndpointAPI, discordgo.EndpointChannels = oldAPI, oldChannels }()

	s, _ := discordgo.New("Bot test-token")
	s.Client = server.Client()
	p := &Platform{session: s}

	labels := []string{"Send", "Skip", "Edit", "Later", "Never", "Sixth"}
	if err := p.SendWithActionButtons(context.Background(), replyContext{channelID: "ch-1"}, "Reply to Dana?", labels); err != nil {
		t.Fatalf("SendWithActionButtons: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("posts = %d, want 1", len(payloads))
	}
	rows, _ := payloads[0]["components"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (5 + 1)", len(rows))
	}
	first := rows[0].(map[string]any)["components"].([]any)[0].(map[string]any)
	if first["custom_id"] != "btn:Send" || first["label"] != "Send" {
		t.Fatalf("first button = %#v", first)
	}

	// Too long for one post: refused, nothing sent (a click must quote it all).
	long := strings.Repeat("a", maxActionPostLen+1)
	if err := p.SendWithActionButtons(context.Background(), replyContext{channelID: "ch-1"}, long, labels); err == nil {
		t.Fatal("expected error for a post over the limit")
	}
	if len(payloads) != 1 {
		t.Fatalf("posts = %d after oversize send, want 1", len(payloads))
	}

	// Slash-command style buttons (perm:, askq:) still need an interaction.
	if err := p.SendWithButtons(context.Background(), replyContext{channelID: "ch-1"}, "x", [][]core.ButtonOption{{{Text: "Allow", Data: "perm:allow"}}}); err != core.ErrNotSupported {
		t.Fatalf("SendWithButtons(replyContext) err = %v, want ErrNotSupported", err)
	}
}

func TestWithClickMarker_FitsLimit(t *testing.T) {
	got := withClickMarker(strings.Repeat("é", maxDiscordLen), "✅ Send")
	if n := utf8.RuneCountInString(got); n > maxDiscordLen {
		t.Fatalf("len = %d, over %d", n, maxDiscordLen)
	}
	if !strings.HasSuffix(got, "\n\n> ✅ Send") {
		t.Fatalf("marker missing: %q", got[len(got)-20:])
	}
	if withClickMarker("hi", "x") != "hi\n\n> x" {
		t.Fatal("short post changed")
	}
}

func TestActionButtonMessage_QuotesPost(t *testing.T) {
	got := actionButtonMessage("Send", "Reply to Dana?\nDraft: hi")
	want := "[Clicked button \"Send\" on this message]\n> Reply to Dana?\n> Draft: hi"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
