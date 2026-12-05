package discord

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
)

func init() {
	core.RegisterPlatform("discord", New)
}

const maxDiscordLen = 2000

// maxActionPostLen leaves room for the "> ✅ <label>" marker (label ≤ 80)
// added on click, so the post never has to be trimmed.
const maxActionPostLen = maxDiscordLen - 100

type replyContext struct {
	channelID  string
	messageID  string
	threadID   string
	sessionKey string // session the reply belongs to; recorded on channel posts so a thread opened on them continues it
	// agentSessionID, set by TagAgentSession, is recorded on channel posts
	// instead of sessionKey: a thread opened on them resumes that agent session.
	agentSessionID string
}

// interactionReplyCtx handles Discord slash command (Application Command)
// responses. The first reply edits the deferred interaction response;
// subsequent replies use followup messages.
type interactionReplyCtx struct {
	interaction *discordgo.Interaction
	channelID   string
	mu          sync.Mutex
	firstDone   bool
}

type progressPlatform struct {
	*Platform
}

type Platform struct {
	token                      string
	allowFrom                  string
	guildID                    string // optional: per-guild registration (instant) vs global (up to 1h propagation)
	allowedChannels            map[string]struct{}
	deniedChannels             map[string]struct{}
	progressStyle              string
	groupReplyAll              bool
	shareSessionInChannel      bool
	threadIsolation            bool
	respondToAtEveryoneAndHere bool
	proxyURL                   *url.URL
	session                    *discordgo.Session
	handler                    core.MessageHandler
	botID                      string
	appID                      string
	channelNameCache           sync.Map // channelID -> name
	botRoleIDs                 sync.Map // guildID -> bot managed role ID
	readyCh                    chan struct{}
	seenMsgs                   sync.Map     // message ID dedup: prevents duplicate MessageCreate events
	sessionAnchors             sync.Map     // bot post / thread ID -> sessionAnchor
	starterPosts               sync.Map     // thread ID -> starterPost it was opened on (text "" if not a bot post)
	starterSweptAt             atomic.Int64 // unix time of the last expired-starter sweep
	anchorSweptAt              atomic.Int64 // unix time of the last expired-anchor sweep
	seenInteractions           sync.Map     // interaction ID dedup: prevents duplicate slash/button events
	seenActionPosts            sync.Map     // message IDs whose action button was already clicked
	self                       core.Platform

	// Gateway health. discordgo reports a connection as open as soon as it
	// has written IDENTIFY/RESUME, and its own watchdog only checks heartbeat
	// ACKs, so a resume Discord silently drops leaves a live, ACKing socket
	// that never delivers an event. gwConfirmed tracks whether Discord has
	// actually confirmed a session (READY/RESUMED) on the current connection.
	gwMu            sync.Mutex
	gwConfirmed     bool
	gwEverConfirmed bool
	gwUnconfirmedAt time.Time
	gwStopping      bool
	gwStopCh        chan struct{}
	gwStopOnce      sync.Once
	gwWatchOnce     sync.Once

	// lastSeenMsgs is the newest message ID observed per served channel. It
	// anchors the post-reconnect backfill: Discord never redelivers events
	// after a session is invalidated, so anything sent during an outage has
	// to be fetched over REST.
	lastSeenMu   sync.Mutex
	lastSeenMsgs map[string]string
}

func New(opts map[string]any) (core.Platform, error) {
	token, _ := opts["token"].(string)
	if token == "" {
		return nil, fmt.Errorf("discord: token is required")
	}
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom("discord", allowFrom)
	guildID, _ := opts["guild_id"].(string)
	var allowedChannels map[string]struct{}
	if v, _ := opts["allowed_channels"].(string); v != "" {
		allowedChannels = make(map[string]struct{})
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				allowedChannels[id] = struct{}{}
			}
		}
	}
	var deniedChannels map[string]struct{}
	if v, _ := opts["denied_channels"].(string); v != "" {
		deniedChannels = make(map[string]struct{})
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				deniedChannels[id] = struct{}{}
			}
		}
	}
	groupReplyAll, _ := opts["group_reply_all"].(bool)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	threadIsolation, _ := opts["thread_isolation"].(bool)
	respondToAtEveryoneAndHere, _ := opts["respond_to_at_everyone_and_here"].(bool)
	progressStyle := "legacy"
	if v, ok := opts["progress_style"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "legacy":
			progressStyle = "legacy"
		case "compact", "card":
			progressStyle = strings.ToLower(strings.TrimSpace(v))
		default:
			return nil, fmt.Errorf("discord: invalid progress_style %q (want legacy, compact, or card)", v)
		}
	}

	var proxyU *url.URL
	if proxyStr, _ := opts["proxy"].(string); proxyStr != "" {
		u, err := url.Parse(proxyStr)
		if err != nil {
			return nil, fmt.Errorf("discord: invalid proxy URL %q: %w", proxyStr, err)
		}
		if user, _ := opts["proxy_username"].(string); user != "" {
			pass, _ := opts["proxy_password"].(string)
			u.User = url.UserPassword(user, pass)
		}
		proxyU = u
	}

	base := &Platform{
		token:                      token,
		allowFrom:                  allowFrom,
		guildID:                    guildID,
		allowedChannels:            allowedChannels,
		deniedChannels:             deniedChannels,
		progressStyle:              progressStyle,
		groupReplyAll:              groupReplyAll,
		shareSessionInChannel:      shareSessionInChannel,
		readyCh:                    make(chan struct{}),
		gwStopCh:                   make(chan struct{}),
		lastSeenMsgs:               make(map[string]string),
		threadIsolation:            threadIsolation,
		respondToAtEveryoneAndHere: respondToAtEveryoneAndHere,
		proxyURL:                   proxyU,
	}
	if progressStyle == "compact" || progressStyle == "card" {
		wrapped := &progressPlatform{Platform: base}
		base.self = wrapped
		return wrapped, nil
	}
	base.self = base
	return base, nil
}

func (p *Platform) Name() string { return "discord" }

func (p *Platform) selfPlatform() core.Platform {
	if p != nil && p.self != nil {
		return p.self
	}
	return p
}

func (p *Platform) dispatchMessage(msg *core.Message) {
	if p == nil || p.handler == nil {
		return
	}
	p.handler(p.selfPlatform(), msg)
}

func (p *progressPlatform) ProgressStyle() string {
	switch strings.ToLower(strings.TrimSpace(p.progressStyle)) {
	case "", "legacy":
		return "legacy"
	case "compact":
		return "compact"
	case "card":
		return "card"
	default:
		return "legacy"
	}
}

func (p *progressPlatform) SupportsProgressCardPayload() bool {
	return p.ProgressStyle() == "card"
}

func (p *Platform) makeSessionKey(channelID string, userID string) string {
	return buildSessionKey(channelID, userID, p.shareSessionInChannel)
}

func rememberDedupID(store *sync.Map, id string) bool {
	if id == "" {
		return true
	}
	if _, loaded := store.LoadOrStore(id, struct{}{}); loaded {
		return false
	}
	time.AfterFunc(2*time.Minute, func() { store.Delete(id) })
	return true
}

// sessionAnchorTTL bounds how long after a bot post a thread opened on it
// (or a reply to it) still continues the session that wrote it. Anchors live
// in memory only, so a restart forgets them and such threads start fresh.
const sessionAnchorTTL = 7 * 24 * time.Hour

type sessionAnchor struct {
	sessionKey     string
	agentSessionID string // set instead of sessionKey: a thread opened on the post resumes this agent session
	at             time.Time
}

// anchorSession records that messages keyed by id (a bot post's message ID,
// which is also the ID of any thread opened on it, or a thread already routed
// to a session) continue sessionKey.
func (p *Platform) anchorSession(id, sessionKey string) {
	if sessionKey == "" {
		return
	}
	p.storeAnchor(id, sessionAnchor{sessionKey: sessionKey})
}

func (p *Platform) storeAnchor(id string, a sessionAnchor) {
	if id == "" {
		return
	}
	now := time.Now()
	a.at = now
	p.sessionAnchors.Store(id, a)
	if last := p.anchorSweptAt.Load(); now.Unix()-last > 3600 && p.anchorSweptAt.CompareAndSwap(last, now.Unix()) {
		p.sessionAnchors.Range(func(k, v any) bool {
			if now.Sub(v.(sessionAnchor).at) > sessionAnchorTTL {
				p.sessionAnchors.Delete(k)
			}
			return true
		})
	}
}

// rememberBotMessage anchors a bot post in a channel to the session that
// wrote it. Posts inside a thread are skipped: they already share that
// thread's session.
func (p *Platform) rememberBotMessage(rc replyContext, messageID string) {
	if rc.threadID != "" {
		return
	}
	if rc.agentSessionID != "" {
		p.storeAnchor(messageID, sessionAnchor{sessionKey: rc.sessionKey, agentSessionID: rc.agentSessionID})
		return
	}
	p.anchorSession(messageID, rc.sessionKey)
}

// TagAgentSession implements core.AgentSessionTagger.
func (p *Platform) TagAgentSession(rctx any, agentSessionID string) (any, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("discord: cannot tag a %T post", rctx)
	}
	return tagAgentSession(rc, agentSessionID, sessionThreadOps{session: p.session})
}

// tagAgentSession marks rc's posts so a thread opened on them resumes
// agentSessionID. A reconstructed "discord:<id>" key can't tell a thread from
// a shared-session channel, so a thread target is checked: posts inside a
// thread can't have threads opened on them.
func tagAgentSession(rc replyContext, agentSessionID string, ops discordThreadOps) (replyContext, error) {
	if rc.threadID != "" {
		ch, err := ops.ResolveChannel(rc.threadID)
		if err != nil {
			return rc, fmt.Errorf("discord: resolve post target %s: %w", rc.threadID, err)
		}
		if isThreadChannelType(ch.Type) {
			return rc, fmt.Errorf("discord: post target %s is a thread", rc.threadID)
		}
		rc.threadID = ""
	}
	rc.agentSessionID = agentSessionID
	return rc, nil
}

// agentSessionAnchor returns the agent session a thread opened on a tagged
// post (thread ID == post ID) resumes.
func (p *Platform) agentSessionAnchor(threadID string) string {
	v, ok := p.sessionAnchors.Load(threadID)
	if !ok {
		return ""
	}
	a := v.(sessionAnchor)
	if time.Since(a.at) > sessionAnchorTTL {
		return ""
	}
	return a.agentSessionID
}

// unanchoredStarter returns the bot post m's fresh thread has no session for,
// so the agent can see what the user is answering: the bot post m replies
// to, else the post the thread was opened on (thread ID == post ID). Posts
// sent straight through the API (scripts, crons) record no anchor, and
// anchors don't survive a restart.
func (p *Platform) unanchoredStarter(m *discordgo.MessageCreate, threadID, parentID string) string {
	if ref := m.MessageReference; ref != nil && ref.Type == discordgo.MessageReferenceTypeDefault &&
		(ref.ChannelID == "" || ref.ChannelID == m.ChannelID) && m.ReferencedMessage != nil {
		if c := starterContext(m.ReferencedMessage, p.botID); c != "" {
			return c
		}
	}
	// A thread started on the user's own message has no post to show.
	if parentID == "" || parentID == threadID || threadID == m.ID {
		return ""
	}
	if v, ok := p.starterPosts.Load(threadID); ok {
		return v.(starterPost).text
	}
	post, err := p.session.ChannelMessage(parentID, threadID)
	if err != nil { // not cached, so a transient failure is retried next message
		slog.Debug("discord: no starter post for thread", "thread", threadID, "error", err)
		return ""
	}
	c := starterContext(post, p.botID)
	p.storeStarter(threadID, c)
	return c
}

type starterPost struct {
	text string
	at   time.Time
}

// storeStarter caches a thread's starter post, sweeping entries older than
// sessionAnchorTTL at most hourly so the cache stays bounded.
func (p *Platform) storeStarter(threadID, text string) {
	now := time.Now()
	p.starterPosts.Store(threadID, starterPost{text: text, at: now})
	if last := p.starterSweptAt.Load(); now.Unix()-last > 3600 && p.starterSweptAt.CompareAndSwap(last, now.Unix()) {
		p.starterPosts.Range(func(k, v any) bool {
			if now.Sub(v.(starterPost).at) > sessionAnchorTTL {
				p.starterPosts.Delete(k)
			}
			return true
		})
	}
}

// starterContext frames a bot post for the agent, or returns "" if post is
// not the bot's or has no text.
func starterContext(post *discordgo.Message, botID string) string {
	if post == nil || post.Author == nil || post.Author.ID != botID {
		return ""
	}
	text := strings.TrimSpace(post.Content)
	for _, e := range post.Embeds {
		text = strings.TrimSpace(text + "\n" + e.Title + "\n" + e.Description)
	}
	if text == "" {
		return ""
	}
	return "[The user is responding to this earlier bot post:]\n" +
		text + "\n[End of post]"
}

// anchoredSessionKey returns the session m continues: that of the thread it
// is in (a thread opened on a bot post shares the post's ID), or that of the
// bot post it replies to in the same channel.
func (p *Platform) anchoredSessionKey(m *discordgo.MessageCreate) string {
	var replyTo []string
	if ref := m.MessageReference; ref != nil && ref.Type == discordgo.MessageReferenceTypeDefault &&
		(ref.ChannelID == "" || ref.ChannelID == m.ChannelID) {
		replyTo = append(replyTo, ref.MessageID)
	}
	userID := ""
	if m.Author != nil {
		userID = m.Author.ID
	}
	return p.anchorFor(userID, m.ChannelID, replyTo...)
}

// anchorFor returns the session anchored to channelID (a thread opened on a
// bot post), else to the first of replyTo that has one. A per-user session is
// only continued by that same user. A thread on a post tagged with an agent
// session resumes that instead (see agentSessionAnchor), so it isn't routed.
func (p *Platform) anchorFor(userID, channelID string, replyTo ...string) string {
	for i, id := range append([]string{channelID}, replyTo...) {
		v, ok := p.sessionAnchors.Load(id)
		if !ok {
			continue
		}
		a := v.(sessionAnchor)
		if a.sessionKey == "" || (i == 0 && a.agentSessionID != "") || time.Since(a.at) > sessionAnchorTTL {
			continue
		}
		parts := strings.SplitN(a.sessionKey, ":", 3)
		if len(parts) == 3 && parts[2] != userID {
			continue
		}
		return a.sessionKey
	}
	return ""
}

func buildSessionKey(channelID string, userID string, shareSessionInChannel bool) string {
	if shareSessionInChannel {
		return fmt.Sprintf("discord:%s", channelID)
	}
	return fmt.Sprintf("discord:%s:%s", channelID, userID)
}

// TODO: thread_isolation currently keys each Discord thread as one shared session, so share_session_in_channel=false does not further isolate users within the same thread.
func buildThreadSessionKey(threadID string) string {
	return fmt.Sprintf("discord:%s", threadID)
}

func (rc replyContext) targetChannelID() string {
	if rc.threadID != "" {
		return rc.threadID
	}
	return rc.channelID
}

func (rc replyContext) useThreadChannel() bool {
	return rc.threadID != "" && rc.threadID == rc.channelID
}

type discordThreadOps interface {
	ResolveChannel(channelID string) (*discordgo.Channel, error)
	StartThread(channelID, messageID, name string, archiveDuration int) (*discordgo.Channel, error)
	StartStandaloneThread(channelID, name string, typ discordgo.ChannelType, archiveDuration int) (*discordgo.Channel, error)
	JoinThread(threadID string) error
}

type sessionThreadOps struct {
	session *discordgo.Session
}

func (o sessionThreadOps) ResolveChannel(channelID string) (*discordgo.Channel, error) {
	if o.session == nil {
		return nil, fmt.Errorf("discord: session not initialized")
	}
	if ch, err := o.session.State.Channel(channelID); err == nil && ch != nil {
		return ch, nil
	}
	return o.session.Channel(channelID)
}

func (o sessionThreadOps) StartThread(channelID, messageID, name string, archiveDuration int) (*discordgo.Channel, error) {
	if o.session == nil {
		return nil, fmt.Errorf("discord: session not initialized")
	}
	return o.session.MessageThreadStart(channelID, messageID, name, archiveDuration)
}

func (o sessionThreadOps) StartStandaloneThread(channelID, name string, typ discordgo.ChannelType, archiveDuration int) (*discordgo.Channel, error) {
	if o.session == nil {
		return nil, fmt.Errorf("discord: session not initialized")
	}
	return o.session.ThreadStart(channelID, name, typ, archiveDuration)
}

func (o sessionThreadOps) JoinThread(threadID string) error {
	if o.session == nil {
		return fmt.Errorf("discord: session not initialized")
	}
	return o.session.ThreadJoin(threadID)
}

func isThreadChannelType(t discordgo.ChannelType) bool {
	switch t {
	case discordgo.ChannelTypeGuildNewsThread,
		discordgo.ChannelTypeGuildPublicThread,
		discordgo.ChannelTypeGuildPrivateThread:
		return true
	default:
		return false
	}
}

func truncateDiscordThreadName(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func threadNameForMessage(m *discordgo.MessageCreate, botID string) string {
	name := stripDiscordMention(m.Content, botID)
	name = strings.Join(strings.Fields(strings.ReplaceAll(name, "\n", " ")), " ")
	if name == "" && m.Author != nil {
		name = "cc " + m.Author.Username
	}
	if name == "" {
		name = "cc session"
	}
	return truncateDiscordThreadName(name, 90)
}

func freshThreadName(title string) string {
	name := strings.Join(strings.Fields(strings.ReplaceAll(title, "\n", " ")), " ")
	if name == "" {
		name = "cc cron"
	}
	return truncateDiscordThreadName(name, 90)
}

func standaloneThreadType(parentType discordgo.ChannelType) (discordgo.ChannelType, bool) {
	switch parentType {
	case discordgo.ChannelTypeGuildText:
		return discordgo.ChannelTypeGuildPublicThread, true
	case discordgo.ChannelTypeGuildNews:
		return discordgo.ChannelTypeGuildNewsThread, true
	default:
		return 0, false
	}
}

func parseDiscordSessionKeyChannelID(sessionKey string) (string, error) {
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 2 || parts[0] != "discord" || parts[1] == "" {
		return "", fmt.Errorf("discord: invalid session key %q", sessionKey)
	}
	return parts[1], nil
}

func resolveSessionKeyForChannel(channelID, userID string, shareSessionInChannel bool, threadIsolation bool, ops discordThreadOps) string {
	if !threadIsolation {
		return buildSessionKey(channelID, userID, shareSessionInChannel)
	}
	ch, err := ops.ResolveChannel(channelID)
	if err != nil {
		slog.Warn("discord: resolve channel for session key failed, falling back", "channel", channelID, "error", err)
		return buildSessionKey(channelID, userID, shareSessionInChannel)
	}
	if isThreadChannelType(ch.Type) {
		return buildThreadSessionKey(channelID)
	}
	return buildSessionKey(channelID, userID, shareSessionInChannel)
}

// resolveParentChannelID returns the ID of the parent guild channel a message
// or interaction belongs to, looking through threads. Returns channelID
// unchanged when it isn't a thread or when ParentID is unavailable.
//
// This is the workspace-binding identity for thread-isolation mode: we want
// `<base_dir>/<parent-channel-name>` to drive auto-bind, not `<thread-name>`.
func resolveParentChannelID(channelID string, ops discordThreadOps) string {
	ch, err := ops.ResolveChannel(channelID)
	if err != nil {
		slog.Debug("discord: resolve channel for parent lookup failed", "channel", channelID, "error", err)
		return channelID
	}
	if isThreadChannelType(ch.Type) && ch.ParentID != "" {
		return ch.ParentID
	}
	return channelID
}

// resolveThreadReplyContext routes a guild message into a Discord thread for
// thread_isolation mode and returns the per-thread session key, the reply
// context, and the parent channel ID.
//
// parentChannelID is the channel the thread lives under (or, for messages
// posted directly into an existing thread, the thread's ParentID). It is
// distinct from the thread itself: it's what callers should stamp onto
// Message.ChannelKey so multi-workspace auto-bind keys by channel name
// rather than thread name. Without this distinction, threads break the
// "channel name → workspace folder" convention because Discord threads
// have their own names that rarely match a workspace directory.
func resolveThreadReplyContext(m *discordgo.MessageCreate, botID string, ops discordThreadOps) (string, replyContext, string, error) {
	ch, err := ops.ResolveChannel(m.ChannelID)
	if err != nil {
		return "", replyContext{}, "", fmt.Errorf("resolve channel %s: %w", m.ChannelID, err)
	}
	if isThreadChannelType(ch.Type) {
		// Message posted directly inside an existing thread. The parent
		// channel comes from ch.ParentID; fall back to m.ChannelID only
		// if Discord didn't populate it (defensive — discordgo always
		// sets ParentID for thread channels).
		parentChannelID := ch.ParentID
		if parentChannelID == "" {
			parentChannelID = m.ChannelID
		}
		if err := ops.JoinThread(m.ChannelID); err != nil {
			slog.Debug("discord: join existing thread failed", "thread", m.ChannelID, "error", err)
		}
		rc := replyContext{channelID: m.ChannelID, messageID: m.ID, threadID: m.ChannelID}
		return buildThreadSessionKey(m.ChannelID), rc, parentChannelID, nil
	}
	if m.Message != nil && m.Message.Thread != nil && m.Message.Thread.ID != "" {
		threadID := m.Message.Thread.ID
		if err := ops.JoinThread(threadID); err != nil {
			slog.Debug("discord: join attached thread failed", "thread", threadID, "error", err)
		}
		rc := replyContext{channelID: threadID, messageID: m.ID, threadID: threadID}
		return buildThreadSessionKey(threadID), rc, m.ChannelID, nil
	}
	if m.Flags&discordgo.MessageFlagsHasThread != 0 {
		threadID := m.ID
		if err := ops.JoinThread(threadID); err != nil {
			slog.Debug("discord: join message thread failed", "thread", threadID, "error", err)
		}
		rc := replyContext{channelID: threadID, messageID: m.ID, threadID: threadID}
		return buildThreadSessionKey(threadID), rc, m.ChannelID, nil
	}

	thread, err := ops.StartThread(m.ChannelID, m.ID, threadNameForMessage(m, botID), 1440)
	if err != nil {
		return "", replyContext{}, "", fmt.Errorf("start thread for message %s: %w", m.ID, err)
	}
	if err := ops.JoinThread(thread.ID); err != nil {
		slog.Debug("discord: join new thread failed", "thread", thread.ID, "error", err)
	}
	rc := replyContext{channelID: thread.ID, messageID: m.ID, threadID: thread.ID}
	return buildThreadSessionKey(thread.ID), rc, m.ChannelID, nil
}

func resolveCronReplyTarget(sessionKey, title string, ops discordThreadOps) (string, replyContext, error) {
	channelID, err := parseDiscordSessionKeyChannelID(sessionKey)
	if err != nil {
		return "", replyContext{}, err
	}

	ch, err := ops.ResolveChannel(channelID)
	if err != nil {
		return "", replyContext{}, fmt.Errorf("resolve channel %s: %w", channelID, err)
	}
	parentChannelID := channelID
	parentType := ch.Type
	if isThreadChannelType(ch.Type) {
		if ch.ParentID == "" {
			return "", replyContext{}, core.ErrNotSupported
		}
		parent, err := ops.ResolveChannel(ch.ParentID)
		if err != nil {
			return "", replyContext{}, fmt.Errorf("resolve parent channel %s: %w", ch.ParentID, err)
		}
		parentChannelID = ch.ParentID
		parentType = parent.Type
	}

	threadType, ok := standaloneThreadType(parentType)
	if !ok {
		return "", replyContext{}, core.ErrNotSupported
	}

	thread, err := ops.StartStandaloneThread(parentChannelID, freshThreadName(title), threadType, 1440)
	if err != nil {
		return "", replyContext{}, fmt.Errorf("start thread in channel %s: %w", parentChannelID, err)
	}
	if err := ops.JoinThread(thread.ID); err != nil {
		slog.Debug("discord: join fresh thread failed", "thread", thread.ID, "error", err)
	}

	rc := replyContext{channelID: thread.ID, threadID: thread.ID}
	return buildThreadSessionKey(thread.ID), rc, nil
}

// RegisterCommands registers bot commands with Discord for the slash command menu.
func (p *Platform) RegisterCommands(commands []core.BotCommandInfo) error {
	// Wait for Ready event to ensure appID is populated
	select {
	case <-p.readyCh:
	case <-time.After(15 * time.Second):
		return fmt.Errorf("discord: timed out waiting for Ready event")
	}

	var cmds []*discordgo.ApplicationCommand
	for _, c := range commands {
		if len(c.Command) > 32 {
			slog.Warn("discord: command name > 32 skip " + c.Command)
			continue
		}
		desc := c.Description
		if runes := []rune(desc); len(runes) > 100 {
			desc = string(runes[:97]) + "..."
		}
		cmds = append(cmds, &discordgo.ApplicationCommand{
			Name:        c.Command,
			Description: desc,
			// A trick to be able to input any args
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Description: "optional args",
					Name:        "args",
					Required:    false,
				},
			},
		})
	}

	// Discord allows max 100 commands per bulk overwrite (guild or global).
	if len(cmds) > 100 {
		slog.Warn("discord: truncating commands to Discord limit of 100", "total", len(cmds), "dropped", len(cmds)-100)
		cmds = cmds[:100]
	}

	if len(cmds) == 0 {
		slog.Debug("discord: no commands to register")
		return nil
	}

	registered, err := p.session.ApplicationCommandBulkOverwrite(p.appID, p.guildID, cmds)
	if err != nil {
		slog.Error("discord: failed to register slash commands — "+
			"make sure the bot was invited with BOTH 'bot' AND 'applications.commands' OAuth2 scopes. "+
			"Re-invite URL: https://discord.com/oauth2/authorize?client_id="+p.appID+
			"&scope=bot+applications.commands&permissions=2147485696",
			"error", err, "guild_id", p.guildID)
		return err
	}
	scope := "global (may take up to 1h to appear — set guild_id for instant)"
	if p.guildID != "" {
		scope = "guild:" + p.guildID
	}
	slog.Info("discord: registered slash commands", "count", len(registered), "scope", scope)

	return nil
}

func (p *Platform) Start(handler core.MessageHandler) error {
	p.handler = handler

	session, err := discordgo.New("Bot " + p.token)
	if err != nil {
		return fmt.Errorf("discord: create session: %w", err)
	}
	if p.proxyURL != nil {
		transport := &http.Transport{Proxy: http.ProxyURL(p.proxyURL)}
		session.Client = &http.Client{Transport: transport, Timeout: 60 * time.Second}
		session.Dialer = &websocket.Dialer{Proxy: http.ProxyURL(p.proxyURL)}
		slog.Info("discord: using proxy", "proxy", p.proxyURL.Host)
	}
	p.session = session

	// discordgo defaults to LogError, which hides the reconnect/resume
	// bookkeeping needed to diagnose a gateway that goes deaf.
	session.LogLevel = discordgo.LogWarning

	session.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentMessageContent

	session.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		p.botID = r.User.ID
		p.appID = r.User.ID
		slog.Info("discord: connected", "bot", r.User.Username+"#"+r.User.Discriminator)
		p.markGatewayConfirmed("ready")
		// Signal readiness before guild role lookups so RegisterCommands
		// is not blocked by slow API calls when there are many guilds.
		select {
		case <-p.readyCh:
		default:
			close(p.readyCh)
		}
		for _, g := range r.Guilds {
			if g == nil || g.ID == "" || g.Unavailable {
				continue
			}
			p.cacheBotRoleIDForGuild(s, g.ID, g.Roles)
		}
	})

	session.AddHandler(func(s *discordgo.Session, r *discordgo.Resumed) {
		p.markGatewayConfirmed("resumed")
	})

	session.AddHandler(func(s *discordgo.Session, d *discordgo.Disconnect) {
		p.markGatewayUnconfirmed("disconnected")
	})

	session.AddHandler(func(s *discordgo.Session, g *discordgo.GuildCreate) {
		if g == nil || g.Guild == nil || g.ID == "" || g.Unavailable {
			return
		}
		p.cacheBotRoleIDForGuild(s, g.ID, g.Roles)
	})

	session.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		p.handleMessageCreate(s, m)
	})

	session.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		p.handleInteraction(s, i)
	})

	if err := session.Open(); err != nil {
		return fmt.Errorf("discord: open gateway: %w", err)
	}

	p.armGatewayClock()
	p.gwWatchOnce.Do(func() { go p.watchGateway() })

	return nil
}

// handleMessageCreate processes one inbound message. It is shared by the
// gateway MESSAGE_CREATE handler and by backfillMissed, so replayed messages
// go through exactly the same dedup, allow-list and mention gating.
func (p *Platform) handleMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	// Deduplicate: Discord gateway may deliver the same event twice
	if !rememberDedupID(&p.seenMsgs, m.ID) {
		slog.Debug("discord: ignoring duplicate message", "msg_id", m.ID)
		return
	}

	if m.Author.Bot || m.Author.ID == p.botID {
		return
	}
	if core.IsOldMessage(m.Timestamp) {
		slog.Debug("discord: ignoring old message after restart", "timestamp", m.Timestamp)
		return
	}
	if !core.AllowList(p.allowFrom, m.Author.ID) {
		slog.Debug("discord: message from unauthorized user", "user", m.Author.ID)
		return
	}
	if len(p.allowedChannels) > 0 {
		if _, ok := p.allowedChannels[m.ChannelID]; !ok {
			slog.Debug("discord: message from non-allowed channel", "channel", m.ChannelID)
			return
		}
	}
	if len(p.deniedChannels) > 0 {
		if _, ok := p.deniedChannels[m.ChannelID]; ok {
			slog.Debug("discord: message from denied channel", "channel", m.ChannelID)
			return
		}
	}

	// This is a channel we serve: anchor the backfill window here, before the
	// mention gating, so ordinary chatter does not get refetched later.
	p.rememberLastSeen(m.ChannelID, m.ID)

	// Only what a user typed. System notices are authored by the user who caused them and carry text: opening a
	// thread posts one with the thread name in the parent channel (the thread's own messages already reach its
	// session, so answering it puts a second reply in the parent), renaming a channel posts the new name.
	if m.Type != discordgo.MessageTypeDefault && m.Type != discordgo.MessageTypeReply {
		slog.Debug("discord: ignoring system message", "type", m.Type, "channel", m.ChannelID)
		return
	}

	// In guild channels, only respond when the bot is @mentioned (unless group_reply_all).
	// Check both user mentions and role mentions (Discord auto-creates a managed role
	// for each bot; users may @ the role instead of the user).
	botRoleID := p.botRoleIDForGuild(m.GuildID)
	if botRoleID == "" && m.GuildID != "" {
		p.cacheBotRoleIDForGuild(s, m.GuildID, nil)
		botRoleID = p.botRoleIDForGuild(m.GuildID)
	}
	if m.GuildID != "" && !p.groupReplyAll {
		if !isDiscordBotMention(m, p.botID, botRoleID, p.respondToAtEveryoneAndHere) {
			slog.Debug("discord: ignoring guild message without bot mention", "channel", m.ChannelID)
			return
		}
		m.Content = stripDiscordMentionWithRole(m.Content, p.botID, botRoleID)
		if m.MentionEveryone {
			m.Content = stripEveryoneHere(m.Content)
		}
	}

	slog.Debug("discord: message received", "user", m.Author.Username, "channel", m.ChannelID)

	sessionKey := p.makeSessionKey(m.ChannelID, m.Author.ID)
	rctx := replyContext{channelID: m.ChannelID, messageID: m.ID, sessionKey: sessionKey}
	// channelKey pins workspace binding to the parent channel even when
	// thread_isolation rewrites SessionKey to a thread ID. Without it,
	// effectiveChannelID() would extract the thread ID from SessionKey
	// and multi-workspace auto-bind would try to match `<base_dir>/<thread-name>`,
	// which never exists. Empty value falls back to SessionKey extraction
	// (the historical, non-isolated behavior).
	channelKey := ""
	if p.threadIsolation && m.GuildID != "" {
		threadSessionKey, threadCtx, parentChannelID, err := resolveThreadReplyContext(m, p.botID, sessionThreadOps{session: p.session})
		if err != nil {
			slog.Warn("discord: thread isolation setup failed, falling back", "message", m.ID, "channel", m.ChannelID, "error", err)
		} else {
			sessionKey = threadSessionKey
			rctx = threadCtx
			channelKey = parentChannelID
		}
	}

	// A thread opened on (or a reply to) a bot post continues the session
	// that wrote it; replies still go where this message came from.
	anchored := p.anchoredSessionKey(m)
	if anchored != "" && anchored != sessionKey {
		if rctx.threadID != "" { // never anchor a main channel to one session
			p.anchorSession(rctx.targetChannelID(), anchored)
		}
		sessionKey = anchored
		rctx.sessionKey = anchored
	}

	images, files, audio := classifyAttachments(m.Attachments, downloadURL)

	if m.Content == "" && len(images) == 0 && len(files) == 0 && audio == nil {
		return
	}

	msg := &core.Message{
		SessionKey: sessionKey, ChannelKey: channelKey, Platform: "discord",
		MessageID: m.ID,
		UserID:    m.Author.ID, UserName: m.Author.Username,
		ChatName: p.resolveChannelName(m.ChannelID),
		Content:  m.Content, Images: images, Files: files, Audio: audio, ReplyCtx: rctx,
	}
	// Only the thread's shared session resumes it, never per-user ones.
	if rctx.threadID != "" && sessionKey == buildThreadSessionKey(m.ChannelID) {
		msg.ResumeAgentSessionID = p.agentSessionAnchor(m.ChannelID)
	}
	if anchored == "" && msg.ResumeAgentSessionID == "" && rctx.threadID != "" {
		msg.StarterContent = p.unanchoredStarter(m, rctx.threadID, channelKey)
	}
	p.dispatchMessage(msg)
}

// handleInteraction processes incoming Discord command and button interactions.
func (p *Platform) handleInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !rememberDedupID(&p.seenInteractions, i.ID) {
		slog.Debug("discord: ignoring duplicate interaction", "interaction_id", i.ID, "type", i.Type)
		return
	}

	userID, userName := "", ""
	if i.Member != nil && i.Member.User != nil {
		userID = i.Member.User.ID
		userName = i.Member.User.Username
	} else if i.User != nil {
		userID = i.User.ID
		userName = i.User.Username
	}

	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("discord: interaction from unauthorized user", "user", userID)
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "You are not authorized to use this bot.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	switch i.Type {
	case discordgo.InteractionMessageComponent:
		p.handleComponentInteraction(s, i, userID, userName)
		return
	case discordgo.InteractionApplicationCommand:
	default:
		return
	}

	var rctx any
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		// Defer must usually happen within ~3s; if it fails (e.g. "Unknown interaction"),
		// aborting here drops the command entirely (#258). Fall back to normal channel
		// messages — sendInteraction already falls back similarly on edit failures.
		slog.Warn("discord: defer interaction failed, continuing with channel replies", "error", err)
		channelID := i.ChannelID
		var rc replyContext
		if ch, chErr := s.Channel(channelID); chErr != nil {
			slog.Debug("discord: channel lookup for slash fallback failed", "channel", channelID, "error", chErr)
			rc = replyContext{channelID: channelID}
		} else {
			rc = replyContextForDeferredInteractionFallback(ch, channelID)
		}
		rctx = rc
	} else {
		rctx = &interactionReplyCtx{
			interaction: i.Interaction,
			channelID:   i.ChannelID,
		}
	}

	data := i.ApplicationCommandData()
	cmdText := reconstructCommand(data)
	channelID := i.ChannelID

	slog.Debug("discord: slash command", "user", userName, "command", cmdText, "channel", channelID)

	ops := sessionThreadOps{session: p.session}
	sessionKey := resolveSessionKeyForChannel(channelID, userID, p.shareSessionInChannel, p.threadIsolation, ops)
	if anchored := p.anchorFor(userID, channelID); anchored != "" {
		sessionKey = anchored
	}
	channelKey := ""
	if p.threadIsolation {
		channelKey = resolveParentChannelID(channelID, ops)
	}

	msg := &core.Message{
		SessionKey: sessionKey, ChannelKey: channelKey, Platform: "discord",
		MessageID: i.ID,
		UserID:    userID, UserName: userName,
		ChatName: p.resolveChannelName(channelID),
		Content:  cmdText, ReplyCtx: rctx,
	}
	p.dispatchMessage(msg)
}

// replyContextForDeferredInteractionFallback builds a replyContext for slash commands
// when InteractionRespond(defer) failed. Thread channels must set threadID so
// sendChannelReply uses ChannelMessageSend instead of ChannelMessageSendReply with an empty ref.
func replyContextForDeferredInteractionFallback(ch *discordgo.Channel, channelID string) replyContext {
	if ch == nil {
		return replyContext{channelID: channelID}
	}
	switch ch.Type {
	case discordgo.ChannelTypeGuildPublicThread, discordgo.ChannelTypeGuildPrivateThread:
		return replyContext{channelID: channelID, threadID: channelID}
	default:
		return replyContext{channelID: channelID}
	}
}

// reconstructCommand converts a Discord interaction back to a text command string
// (e.g. "/config thinking_max_len 200") that the engine can parse.
func reconstructCommand(data discordgo.ApplicationCommandInteractionData) string {
	name := data.Name
	var parts []string
	parts = append(parts, "/"+name)
	for _, opt := range data.Options {
		switch opt.Type {
		case discordgo.ApplicationCommandOptionInteger:
			parts = append(parts, fmt.Sprintf("%d", opt.IntValue()))
		default:
			parts = append(parts, opt.StringValue())
		}
	}
	return strings.Join(parts, " ")
}

func (p *Platform) handleComponentInteraction(s *discordgo.Session, i *discordgo.InteractionCreate, userID, userName string) {
	data := i.MessageComponentData()
	origText := ""
	if i.Message != nil {
		origText = i.Message.Content
	}
	var command, marker, postID string
	switch {
	case strings.HasPrefix(data.CustomID, "cmd:"):
		command = strings.TrimPrefix(data.CustomID, "cmd:")
		marker = command
	case strings.HasPrefix(data.CustomID, core.ActionButtonPrefix):
		// One action per post: a double tap or two users clicking before
		// the buttons are removed must not run it twice. Kept for the
		// process lifetime (one entry per clicked post), unlike the 2-minute
		// event dedup, since a live button could be clicked again later.
		if i.Message != nil {
			postID = i.Message.ID
			if _, clicked := p.seenActionPosts.LoadOrStore(postID, struct{}{}); clicked {
				slog.Info("discord: ignoring second click on action post", "msg_id", postID)
				if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}); err != nil {
					slog.Warn("discord: ack of repeat click failed", "msg_id", postID, "error", err)
				}
				return
			}
		}
		label := strings.TrimPrefix(data.CustomID, core.ActionButtonPrefix)
		command = actionButtonMessage(label, origText)
		marker = "✅ " + label
	default:
		slog.Debug("discord: unknown component interaction", "custom_id", data.CustomID)
		return
	}

	emptyComponents := []discordgo.MessageComponent{}
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    withClickMarker(origText, marker),
			Components: emptyComponents,
		},
	}); err != nil {
		// Dispatch anyway: the edit may have applied server-side, and if the
		// buttons are still live, seenActionPosts stops a second run.
		slog.Warn("discord: command component update failed", "error", err)
	}

	channelID := i.ChannelID
	ops := sessionThreadOps{session: p.session}
	sessionKey := resolveSessionKeyForChannel(channelID, userID, p.shareSessionInChannel, p.threadIsolation, ops)
	// An action post's click goes to the session that posted it, if known.
	var replyTo []string
	if postID != "" {
		replyTo = []string{postID}
	}
	if anchored := p.anchorFor(userID, channelID, replyTo...); anchored != "" {
		sessionKey = anchored
	}
	channelKey := ""
	if p.threadIsolation {
		channelKey = resolveParentChannelID(channelID, ops)
	}
	rc := replyContext{channelID: channelID}
	if i.Message != nil {
		rc.messageID = i.Message.ID
	}
	p.dispatchMessage(&core.Message{
		SessionKey: sessionKey,
		ChannelKey: channelKey,
		Platform:   "discord",
		MessageID:  i.ID,
		UserID:     userID,
		UserName:   userName,
		ChatName:   p.resolveChannelName(channelID),
		Content:    command,
		ReplyCtx:   rc,
	})
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	switch rc := rctx.(type) {
	case *interactionReplyCtx:
		return p.sendInteraction(rc, content)
	case replyContext:
		return p.sendChannelReply(rc, content)
	default:
		return fmt.Errorf("discord: invalid reply context type %T", rctx)
	}
}

// Send sends a new message (not a reply).
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	switch rc := rctx.(type) {
	case *interactionReplyCtx:
		return p.sendInteraction(rc, content)
	case replyContext:
		return p.sendChannel(rc, content)
	default:
		return fmt.Errorf("discord: invalid reply context type %T", rctx)
	}
}

// sendInteraction delivers a message through the Discord interaction response
// mechanism. The first call edits the deferred "thinking" response; subsequent
// calls create followup messages.
func (p *Platform) sendInteraction(ictx *interactionReplyCtx, content string) error {
	chunks := core.SplitMessageCodeFenceAware(wrapTablesInCodeBlocks(content), maxDiscordLen)
	for _, chunk := range chunks {
		ictx.mu.Lock()
		first := !ictx.firstDone
		if first {
			ictx.firstDone = true
		}
		ictx.mu.Unlock()

		var err error
		if first {
			c := chunk
			_, err = p.session.InteractionResponseEdit(ictx.interaction, &discordgo.WebhookEdit{Content: &c})
		} else {
			_, err = p.session.FollowupMessageCreate(ictx.interaction, true, &discordgo.WebhookParams{Content: chunk})
		}

		if err != nil {
			slog.Warn("discord: interaction response failed, falling back to channel message", "error", err)
			_, err = p.session.ChannelMessageSend(ictx.channelID, chunk)
			if err != nil {
				return fmt.Errorf("discord: send fallback: %w", err)
			}
		}
	}
	return nil
}

func (p *Platform) sendChannelReply(rc replyContext, content string) error {
	chunks := core.SplitMessageCodeFenceAware(wrapTablesInCodeBlocks(content), maxDiscordLen)
	for _, chunk := range chunks {
		var sent *discordgo.Message
		var err error
		if rc.useThreadChannel() || rc.messageID == "" {
			sent, err = p.session.ChannelMessageSend(rc.targetChannelID(), chunk)
		} else {
			ref := &discordgo.MessageReference{MessageID: rc.messageID}
			sent, err = p.session.ChannelMessageSendReply(rc.channelID, chunk, ref)
		}
		if err != nil {
			return fmt.Errorf("discord: send: %w", err)
		}
		p.rememberBotMessage(rc, sent.ID)
	}
	return nil
}

func (p *Platform) sendChannel(rc replyContext, content string) error {
	chunks := core.SplitMessageCodeFenceAware(wrapTablesInCodeBlocks(content), maxDiscordLen)
	for _, chunk := range chunks {
		sent, err := p.session.ChannelMessageSend(rc.targetChannelID(), chunk)
		if err != nil {
			return fmt.Errorf("discord: send: %w", err)
		}
		p.rememberBotMessage(rc, sent.ID)
	}
	return nil
}

// SendWithActionButtons implements core.ActionButtonSender: it posts content
// as one channel message with labels as buttons. One message only, because a
// click quotes the post back to the agent and must carry all of it.
func (p *Platform) SendWithActionButtons(ctx context.Context, rctx any, content string, labels []string) error {
	var rc replyContext
	switch c := rctx.(type) {
	case replyContext:
		rc = c
	case *interactionReplyCtx: // session last driven by a slash command
		rc = replyContext{channelID: c.channelID}
	default:
		return fmt.Errorf("discord: action buttons: invalid reply context type %T", rctx)
	}
	content = wrapTablesInCodeBlocks(content)
	if n := utf8.RuneCountInString(content); n > maxActionPostLen {
		return fmt.Errorf("discord: a message with buttons must fit in one post (%d characters, max %d)", n, maxActionPostLen)
	}
	sent, err := p.session.ChannelMessageSendComplex(rc.targetChannelID(), &discordgo.MessageSend{
		Content:    content,
		Components: buildDiscordActionRows(core.ActionButtonRows(labels)),
	})
	if err != nil {
		return fmt.Errorf("discord: send with buttons: %w", err)
	}
	p.rememberBotMessage(rc, sent.ID)
	return nil
}

// SendImage sends an image to the channel or interaction.
// Implements core.ImageSender.
func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	name := img.FileName
	if name == "" {
		name = "image.png"
	}

	newFile := func() *discordgo.File {
		return &discordgo.File{
			Name:        name,
			ContentType: img.MimeType,
			Reader:      bytes.NewReader(img.Data),
		}
	}

	switch rc := rctx.(type) {
	case *interactionReplyCtx:
		rc.mu.Lock()
		first := !rc.firstDone
		if first {
			rc.firstDone = true
		}
		rc.mu.Unlock()

		var err error
		if first {
			_, err = p.session.InteractionResponseEdit(rc.interaction, &discordgo.WebhookEdit{
				Files: []*discordgo.File{newFile()},
			})
		} else {
			_, err = p.session.FollowupMessageCreate(rc.interaction, true, &discordgo.WebhookParams{
				Files: []*discordgo.File{newFile()},
			})
		}
		if err != nil {
			slog.Warn("discord: interaction image failed, falling back to channel message", "error", err)
			_, err = p.session.ChannelMessageSendComplex(rc.channelID, &discordgo.MessageSend{
				Files: []*discordgo.File{newFile()},
			})
			if err != nil {
				return fmt.Errorf("discord: send image fallback: %w", err)
			}
		}
		return nil
	case replyContext:
		_, err := p.session.ChannelMessageSendComplex(rc.targetChannelID(), &discordgo.MessageSend{
			Files: []*discordgo.File{newFile()},
		})
		if err != nil {
			return fmt.Errorf("discord: send image: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("discord: SendImage: invalid reply context type %T", rctx)
	}
}

func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	name := file.FileName
	if name == "" {
		name = "attachment"
	}

	newFile := func() *discordgo.File {
		return &discordgo.File{
			Name:        name,
			ContentType: file.MimeType,
			Reader:      bytes.NewReader(file.Data),
		}
	}

	switch rc := rctx.(type) {
	case *interactionReplyCtx:
		rc.mu.Lock()
		first := !rc.firstDone
		if first {
			rc.firstDone = true
		}
		rc.mu.Unlock()

		var err error
		if first {
			_, err = p.session.InteractionResponseEdit(rc.interaction, &discordgo.WebhookEdit{
				Files: []*discordgo.File{newFile()},
			})
		} else {
			_, err = p.session.FollowupMessageCreate(rc.interaction, true, &discordgo.WebhookParams{
				Files: []*discordgo.File{newFile()},
			})
		}
		if err != nil {
			slog.Warn("discord: interaction file failed, falling back to channel message", "error", err)
			_, err = p.session.ChannelMessageSendComplex(rc.channelID, &discordgo.MessageSend{
				Files: []*discordgo.File{newFile()},
			})
			if err != nil {
				return fmt.Errorf("discord: send file fallback: %w", err)
			}
		}
		return nil
	case replyContext:
		_, err := p.session.ChannelMessageSendComplex(rc.targetChannelID(), &discordgo.MessageSend{
			Files: []*discordgo.File{newFile()},
		})
		if err != nil {
			return fmt.Errorf("discord: send file: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("discord: SendFile: invalid reply context type %T", rctx)
	}
}

// actionButtonMessage is what the agent receives when an action button is
// clicked: the label plus the post it was on, since the session handling the
// click may not be the one that posted it (e.g. a new-per-run cron job).
func actionButtonMessage(label, postText string) string {
	quoted := "> " + strings.ReplaceAll(strings.TrimSpace(postText), "\n", "\n> ")
	return fmt.Sprintf("[Clicked button %q on this message]\n%s", label, quoted)
}

// withClickMarker appends the clicked marker, trimming the post so the edit
// stays within Discord's limit (a failed edit would leave the buttons live).
func withClickMarker(post, marker string) string {
	suffix := "\n\n> " + marker
	r := []rune(post)
	if room := maxDiscordLen - utf8.RuneCountInString(suffix); len(r) > room {
		r = append(r[:max(room-1, 0)], '…')
	}
	return string(r) + suffix
}

func buildDiscordActionRows(rows [][]core.ButtonOption) []discordgo.MessageComponent {
	components := make([]discordgo.MessageComponent, 0, len(rows))
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		buttons := make([]discordgo.MessageComponent, 0, len(row))
		for idx, btn := range row {
			style := discordgo.SecondaryButton
			switch idx {
			case 0:
				style = discordgo.SuccessButton
			case 1:
				style = discordgo.DangerButton
			case 2:
				style = discordgo.PrimaryButton
			}
			buttons = append(buttons, discordgo.Button{
				Label:    btn.Text,
				Style:    style,
				CustomID: btn.Data,
			})
		}
		components = append(components, discordgo.ActionsRow{Components: buttons})
	}
	return components
}

func (p *Platform) SendWithButtons(ctx context.Context, rctx any, content string, buttons [][]core.ButtonOption) error {
	if len(buttons) == 0 {
		return fmt.Errorf("discord: no buttons provided")
	}
	components := buildDiscordActionRows(buttons)
	if len(components) == 0 {
		return fmt.Errorf("discord: no buttons provided")
	}
	rc, ok := rctx.(*interactionReplyCtx)
	if !ok {
		return core.ErrNotSupported
	}
	if err := p.sendInteraction(rc, content); err != nil {
		return err
	}
	_, err := p.session.FollowupMessageCreate(rc.interaction, true, &discordgo.WebhookParams{
		Content:    content,
		Components: components,
	})
	if err != nil {
		return fmt.Errorf("discord: send button followup: %w", err)
	}
	return nil
}

func (p *progressPlatform) ProgressUpdateInterval() time.Duration {
	return 2 * time.Second
}

var _ core.ImageSender = (*Platform)(nil)
var _ core.FileSender = (*Platform)(nil)
var _ core.InlineButtonSender = (*Platform)(nil)
var _ core.ActionButtonSender = (*Platform)(nil)
var _ core.ProgressStyleProvider = (*progressPlatform)(nil)
var _ core.ProgressCardPayloadSupport = (*progressPlatform)(nil)
var _ core.ProgressUpdateThrottler = (*progressPlatform)(nil)

func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// discord:{channelID}:{userID} or discord:{threadID}
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 2 || parts[0] != "discord" {
		return nil, fmt.Errorf("discord: invalid session key %q", sessionKey)
	}
	rc := replyContext{channelID: parts[1], sessionKey: sessionKey}
	if len(parts) == 2 {
		rc.threadID = parts[1]
	}
	return rc, nil
}

// WorkspaceChannelID returns the parent channel for thread session keys, so
// cron runs bind to the same workspace as messages posted in the thread.
func (p *Platform) WorkspaceChannelID(sessionKey string) string {
	channelID, err := parseDiscordSessionKeyChannelID(sessionKey)
	if err != nil {
		return ""
	}
	return resolveParentChannelID(channelID, sessionThreadOps{session: p.session})
}

func (p *Platform) ResolveCronReplyTarget(sessionKey string, title string) (string, any, error) {
	if !p.threadIsolation {
		return "", nil, core.ErrNotSupported
	}
	resolvedSessionKey, rc, err := resolveCronReplyTarget(sessionKey, title, sessionThreadOps{session: p.session})
	if err != nil {
		return "", nil, err
	}
	return resolvedSessionKey, rc, nil
}

// discordPreviewHandle stores the IDs needed to edit or delete a preview message.
type discordPreviewHandle struct {
	channelID string
	messageID string
}

// SendPreviewStart sends a new message and returns a handle for subsequent edits.
func (p *Platform) SendPreviewStart(ctx context.Context, rctx any, content string) (any, error) {
	var channelID string
	var rc replyContext
	switch c := rctx.(type) {
	case replyContext:
		channelID, rc = c.targetChannelID(), c
	case *interactionReplyCtx:
		channelID = c.channelID
	default:
		return nil, fmt.Errorf("discord: invalid reply context type %T", rctx)
	}

	msg := buildDiscordPreviewMessage(content)
	sent, err := p.session.ChannelMessageSendComplex(channelID, msg)
	if err != nil {
		return nil, fmt.Errorf("discord: send preview: %w", err)
	}
	p.rememberBotMessage(rc, sent.ID)
	return &discordPreviewHandle{channelID: channelID, messageID: sent.ID}, nil
}

// UpdateMessage edits an existing message identified by previewHandle.
func (p *Platform) UpdateMessage(ctx context.Context, previewHandle any, content string) error {
	h, ok := previewHandle.(*discordPreviewHandle)
	if !ok {
		return fmt.Errorf("discord: invalid preview handle type %T", previewHandle)
	}
	_, err := p.session.ChannelMessageEditComplex(buildDiscordPreviewEdit(h.channelID, h.messageID, content))
	if err != nil {
		return fmt.Errorf("discord: edit message: %w", err)
	}
	return nil
}

// DeletePreviewMessage removes the preview message so the final response can
// be sent as a fresh message (avoids notification confusion).
func (p *Platform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	h, ok := previewHandle.(*discordPreviewHandle)
	if !ok {
		return fmt.Errorf("discord: invalid preview handle type %T", previewHandle)
	}
	return p.session.ChannelMessageDelete(h.channelID, h.messageID)
}

// StartTyping sends a typing indicator and repeats every 8 seconds
// (Discord typing status lasts ~10s) until the returned stop function is called.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return func() {}
	}
	channelID := rc.channelID
	if rc.targetChannelID() != "" {
		channelID = rc.targetChannelID()
	}
	if channelID == "" {
		return func() {}
	}

	_ = p.session.ChannelTyping(channelID)

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(8 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = p.session.ChannelTyping(channelID)
			}
		}
	}()

	return func() { close(done) }
}

// ResolveChannelName implements core.ChannelNameResolver.
func (p *Platform) ResolveChannelName(channelID string) (string, error) {
	name := p.resolveChannelName(channelID)
	if name == channelID {
		return "", fmt.Errorf("discord: channel name not found for %s", channelID)
	}
	return name, nil
}

func (p *Platform) resolveChannelName(channelID string) string {
	if cached, ok := p.channelNameCache.Load(channelID); ok {
		return cached.(string)
	}
	ch, err := p.session.Channel(channelID)
	if err != nil {
		slog.Debug("discord: resolve channel name failed", "channel", channelID, "error", err)
		return channelID
	}
	name := ch.Name
	if name == "" {
		return channelID
	}
	p.channelNameCache.Store(channelID, name)
	return name
}

func (p *Platform) Stop() error {
	p.gwMu.Lock()
	p.gwStopping = true
	p.gwMu.Unlock()
	p.gwStopOnce.Do(func() { close(p.gwStopCh) })
	if p.session != nil {
		return p.session.Close()
	}
	return nil
}

// stripDiscordMention removes <@botID> and <@!botID> (nick mention) from text.
func stripDiscordMention(text, botID string) string {
	return stripDiscordMentionWithRole(text, botID, "")
}

func stripDiscordMentionWithRole(text, botID string, botRoleID string) string {
	text = strings.ReplaceAll(text, "<@!"+botID+">", "")
	text = strings.ReplaceAll(text, "<@"+botID+">", "")
	if botRoleID != "" {
		text = strings.ReplaceAll(text, "<@&"+botRoleID+">", "")
	}
	return strings.TrimSpace(text)
}

// stripEveryoneHere removes @everyone and @here from text.
func stripEveryoneHere(text string) string {
	text = strings.ReplaceAll(text, "@everyone", "")
	text = strings.ReplaceAll(text, "@here", "")
	return strings.TrimSpace(text)
}

// isDiscordBotMention checks if the message mentions the bot by user ID or managed role ID.
func isDiscordBotMention(m *discordgo.MessageCreate, botID string, botRoleID string, respondToAtEveryoneAndHere bool) bool {
	if respondToAtEveryoneAndHere && m.MentionEveryone {
		return true
	}
	for _, u := range m.Mentions {
		if u != nil && u.ID == botID {
			return true
		}
	}
	if strings.Contains(m.Content, "<@"+botID+">") || strings.Contains(m.Content, "<@!"+botID+">") {
		return true
	}
	for _, roleID := range m.MentionRoles {
		if roleID == botRoleID && roleID != "" {
			return true
		}
	}
	return botRoleID != "" && strings.Contains(m.Content, "<@&"+botRoleID+">")
}

func (p *Platform) botRoleIDForGuild(guildID string) string {
	if guildID == "" {
		return ""
	}
	v, ok := p.botRoleIDs.Load(guildID)
	if !ok {
		return ""
	}
	roleID, _ := v.(string)
	return roleID
}

func (p *Platform) cacheBotRoleIDForGuild(s *discordgo.Session, guildID string, guildRoles []*discordgo.Role) {
	if s == nil || guildID == "" || p.botID == "" {
		return
	}
	roleID, err := p.resolveBotRoleIDForGuild(s, guildID, guildRoles)
	if err != nil {
		slog.Debug("discord: resolve bot managed role failed", "guild", guildID, "error", err)
		return
	}
	if roleID == "" {
		return
	}
	p.botRoleIDs.Store(guildID, roleID)
}

func (p *Platform) resolveBotRoleIDForGuild(s *discordgo.Session, guildID string, guildRoles []*discordgo.Role) (string, error) {
	member, err := s.GuildMember(guildID, p.botID)
	if err != nil {
		return "", fmt.Errorf("fetch bot member: %w", err)
	}
	if member == nil || len(member.Roles) == 0 {
		return "", nil
	}

	memberRoleSet := make(map[string]struct{}, len(member.Roles))
	for _, roleID := range member.Roles {
		memberRoleSet[roleID] = struct{}{}
	}

	roles := guildRoles
	if len(roles) == 0 {
		roles, err = s.GuildRoles(guildID)
		if err != nil {
			return "", fmt.Errorf("fetch guild roles: %w", err)
		}
	}

	for _, role := range roles {
		if role == nil {
			continue
		}
		if _, ok := memberRoleSet[role.ID]; !ok {
			continue
		}
		if role.Managed {
			return role.ID, nil
		}
	}
	return "", nil
}

// classifyAttachments downloads and sorts Discord message attachments into
// images, files, and a single voice/audio attachment based on ContentType.
// Attachments whose ContentType is empty fall back to width/height for
// image detection; anything unrecognized is treated as a generic file so
// PDFs, documents, archives, etc. are not silently dropped. If multiple
// audio attachments appear only the last successful one is kept.
func classifyAttachments(atts []*discordgo.MessageAttachment, download func(string) ([]byte, error)) (images []core.ImageAttachment, files []core.FileAttachment, audio *core.AudioAttachment) {
	for _, att := range atts {
		if att == nil {
			continue
		}
		ct := strings.ToLower(att.ContentType)
		switch {
		case strings.HasPrefix(ct, "audio/"):
			data, err := download(att.URL)
			if err != nil {
				slog.Error("discord: download audio failed", "url", att.URL, "error", err)
				continue
			}
			format := "ogg"
			if parts := strings.SplitN(ct, "/", 2); len(parts) == 2 {
				format = parts[1]
			}
			audio = &core.AudioAttachment{MimeType: ct, Data: data, Format: format}
		case strings.HasPrefix(ct, "image/"), ct == "" && att.Width > 0 && att.Height > 0:
			data, err := download(att.URL)
			if err != nil {
				slog.Error("discord: download image failed", "url", att.URL, "file_name", att.Filename, "error", err)
				continue
			}
			images = append(images, core.ImageAttachment{MimeType: att.ContentType, Data: data, FileName: att.Filename})
		default:
			data, err := download(att.URL)
			if err != nil {
				slog.Error("discord: download file failed", "url", att.URL, "file_name", att.Filename, "error", err)
				continue
			}
			files = append(files, core.FileAttachment{MimeType: att.ContentType, Data: data, FileName: att.Filename})
		}
	}
	return images, files, audio
}

const maxDownloadBytes = 50 << 20 // 50 MiB

func downloadURL(u string) ([]byte, error) {
	resp, err := core.HTTPClient.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: status %d", u, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
}
