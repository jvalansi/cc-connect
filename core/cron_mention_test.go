package core

import (
	"errors"
	"strings"
	"testing"
)

func newMentionTestEngine(t *testing.T, result string) (*Engine, *CronScheduler, *CronStore, *stubCronReplyTargetPlatform) {
	t.Helper()
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewCronStore() error = %v", err)
	}
	scheduler := NewCronScheduler(store)
	platform := &stubCronReplyTargetPlatform{stubPlatformEngine: stubPlatformEngine{n: "discord"}}
	agent := &resultAgent{session: newResultAgentSession(result)}
	e := NewEngine("test", agent, []Platform{platform}, "", LangEnglish)
	t.Cleanup(e.cancel)
	e.cronScheduler = scheduler
	scheduler.RegisterEngine("test", e)
	return e, scheduler, store, platform
}

func TestExecuteCronJob_NoMentionStripsMentions(t *testing.T) {
	e, _, store, platform := newMentionTestEngine(t, "<@729001576802549811> 8 roles sent <@&42>")
	job := &CronJob{ID: "job-1", Project: "test", SessionKey: "discord:channel-1:user-1", Prompt: "digest",
		Description: "Daily digest", Enabled: true, NoMention: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := e.ExecuteCronJob(job); err != nil {
		t.Fatalf("ExecuteCronJob() error = %v", err)
	}
	sent := platform.getSent()
	if len(sent) != 2 || sent[1] != "8 roles sent" {
		t.Fatalf("sent = %#v, want final reply without mentions", sent)
	}
}

func TestCronFailureAlertMentionsUser(t *testing.T) {
	e, scheduler, store, platform := newMentionTestEngine(t, "unused")
	scheduler.SetFailureMention("<@729001576802549811>")
	job := &CronJob{ID: "job-1", Project: "test", SessionKey: "discord:channel-1:user-1", Prompt: "digest",
		Description: "Daily digest", Enabled: true, NoMention: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	// A busy session makes the run fail.
	if !e.sessions.GetOrCreateActive("discord:channel-1:user-1").TryLock() {
		t.Fatal("could not lock session")
	}
	scheduler.executeJob("job-1")

	sent := platform.getSent()
	last := ""
	if len(sent) > 0 {
		last = sent[len(sent)-1]
	}
	if !strings.HasPrefix(last, "<@729001576802549811> ") || !strings.Contains(last, "Daily digest") || !strings.Contains(last, "busy") {
		t.Fatalf("sent = %#v, want a tagged failure alert", sent)
	}
}

func TestCronStoreUpdateNoMention(t *testing.T) {
	store, err := NewCronStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Add(&CronJob{ID: "j", CronExpr: "* * * * *", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if !store.Update("j", "no_mention", true) || !store.Get("j").NoMention {
		t.Fatal("no_mention update did not stick")
	}
}

func TestStripMentions(t *testing.T) {
	cases := map[string]string{
		"<@729001576802549811> Emailed 8 roles": "Emailed 8 roles",
		"hi <@!12> and <@&34> @here @everyone":  "hi and ",
		"<@729001576802549811>":                 "",
		"Slack <@U04ABC> <!channel> done":       "Slack done",
		"Thanks ":                               "Thanks ",
		"mail me at x@y.com":                    "mail me at x@y.com",
		"contact admin@everyone.org":            "contact admin@everyone.org",
		"@here@here":                            "@here",
		"完成@everyone":                           "完成",
		"**@here** digest":                      "**** digest",
		"<@U04ABC|jordan> <!subteam^S1|team> x": "x",
	}
	for in, want := range cases {
		if got := stripMentions(in); got != want {
			t.Errorf("stripMentions(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSendToSessionAsStripsMentionsForNoMentionRun(t *testing.T) {
	e, _, _, platform := newMentionTestEngine(t, "unused")
	state := &interactiveState{platform: platform, noMention: true}
	e.interactiveStates["discord:thread-fresh#cron:s1"] = state
	e.noMentionKeys.Store("discord:thread-fresh", "discord:thread-fresh#cron:s1")
	if err := e.SendToSessionAs("discord:thread-fresh", "<@729001576802549811> pick one", nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	// A later user turn on the same state clears the flag, so its sends keep the mention.
	state.noMention = false
	if err := e.SendToSessionAs("discord:thread-fresh", "<@729001576802549811> yours", nil, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if sent := platform.getSent(); len(sent) != 2 || sent[0] != "pick one" || sent[1] != "<@729001576802549811> yours" {
		t.Fatalf("sent = %#v, want only the cron-turn send stripped", sent)
	}
}

func TestExecuteCronJob_NoMentionBareMentionIsSilent(t *testing.T) {
	e, _, store, platform := newMentionTestEngine(t, "<@729001576802549811>")
	job := &CronJob{ID: "job-1", Project: "test", SessionKey: "discord:channel-1:user-1", Prompt: "digest",
		Description: "Daily digest", Enabled: true, NoMention: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := e.ExecuteCronJob(job); err != nil {
		t.Fatal(err)
	}
	if sent := platform.getSent(); len(sent) != 1 {
		t.Fatalf("sent = %#v, want only the start notice", sent)
	}
}

func TestExecuteCronJob_AgentErrorReturned(t *testing.T) {
	e, _, store, _ := newMentionTestEngine(t, "unused")
	e.agent = &resultAgent{session: &errorAgentSessionForCron{newResultAgentSession("")}}
	job := &CronJob{ID: "job-1", Project: "test", SessionKey: "discord:channel-1:user-1", Prompt: "digest", Enabled: true}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := e.ExecuteCronJob(job); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("ExecuteCronJob() error = %v, want agent error", err)
	}
}

type errorAgentSessionForCron struct{ *resultAgentSession }

func (s *errorAgentSessionForCron) Send(string, []ImageAttachment, []FileAttachment) error {
	s.events <- Event{Type: EventError, Error: errors.New("boom")}
	return nil
}
