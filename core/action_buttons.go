package core

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ActionButtonSender is implemented by platforms that can post a message with
// action buttons and route a click back into the session as a message quoting
// the post (callback data ActionButtonPrefix+label).
type ActionButtonSender interface {
	SendWithActionButtons(ctx context.Context, replyCtx any, content string, labels []string) error
}

// ActionButtonPrefix marks button callback data whose click is sent back to
// the agent as a message quoting the clicked post (see `cc-connect send --button`).
const ActionButtonPrefix = "btn:"

const (
	maxActionButtons     = 25 // Discord: 5 rows of 5
	maxActionButtonLabel = 80 // Discord button label limit, in characters
	actionButtonsPerRow  = 5
)

// ValidateActionButtons checks labels against Discord's component limits.
func ValidateActionButtons(message string, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	if message == "" {
		return fmt.Errorf("buttons require a message")
	}
	if len(labels) > maxActionButtons {
		return fmt.Errorf("at most %d buttons allowed, got %d", maxActionButtons, len(labels))
	}
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		if seen[l] {
			return fmt.Errorf("duplicate button label %q", l)
		}
		seen[l] = true
		if strings.TrimSpace(l) == "" {
			return fmt.Errorf("button label must not be empty")
		}
		if n := utf8.RuneCountInString(l); n > maxActionButtonLabel {
			return fmt.Errorf("button label %q is %d characters, max %d", l, n, maxActionButtonLabel)
		}
	}
	return nil
}

// ActionButtonRows lays labels out in rows of five, each carrying
// ActionButtonPrefix+label as its callback data.
func ActionButtonRows(labels []string) [][]ButtonOption {
	var rows [][]ButtonOption
	for i, l := range labels {
		if i%actionButtonsPerRow == 0 {
			rows = append(rows, nil)
		}
		rows[len(rows)-1] = append(rows[len(rows)-1], ButtonOption{Text: l, Data: ActionButtonPrefix + l})
	}
	return rows
}
