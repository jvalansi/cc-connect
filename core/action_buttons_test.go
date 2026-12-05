package core

import (
	"errors"
	"testing"
)

func TestActionButtonRows(t *testing.T) {
	rows := ActionButtonRows([]string{"a", "b", "c", "d", "e", "f"})
	if len(rows) != 2 || len(rows[0]) != 5 || len(rows[1]) != 1 {
		t.Fatalf("rows = %v, want 5 + 1", rows)
	}
	if rows[1][0] != (ButtonOption{Text: "f", Data: ActionButtonPrefix + "f"}) {
		t.Fatalf("last = %+v", rows[1][0])
	}
}

func TestValidateActionButtons(t *testing.T) {
	if err := ValidateActionButtons("", nil); err != nil {
		t.Fatalf("no buttons: %v", err)
	}
	for name, labels := range map[string][]string{
		"empty":     {" "},
		"duplicate": {"OK", "OK"},
		"too many":  make([]string, 26),
	} {
		if ValidateActionButtons("msg", labels) == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if ValidateActionButtons("", []string{"OK"}) == nil {
		t.Error("buttons without message: expected error")
	}
}

func TestSendToSessionAs_ButtonsNeedActionButtonSender(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.interactiveStates["k"] = &interactiveState{platform: p, replyCtx: "ctx"}
	err := e.SendToSessionAs("k", "msg", nil, nil, "", []string{"OK"})
	if !errors.Is(err, ErrNotSupported) {
		t.Fatalf("err = %v, want ErrNotSupported", err)
	}
}
