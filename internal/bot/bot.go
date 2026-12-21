// Package bot implements the Telegram bot commands via getUpdates long
// polling. Only updates from allowlisted chat IDs are parsed and handled;
// anything else is dropped silently (no reply, message text never logged).
// When AllowedUserIDs is set, the sender (message.from.id) must also be in
// it. Messages sent by bots, on behalf of a chat or channel (sender_chat),
// auto-forwarded from a linked channel or by Telegram's service account
// (777000) are always dropped. Commands addressed to another bot
// (/mute@OtherBot) are ignored.
//
// Commands: /status, /incident <id> (and free text "#<id> ..."),
// /resolve <id> <메모>, /mute [target] [30m], /unmute [target], /help.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// MaxNoteRunes bounds a /resolve note.
const MaxNoteRunes = 500

const (
	defaultPollTimeout    = 25 * time.Second
	defaultCommandTimeout = 120 * time.Second
	defaultMute           = 30 * time.Minute
	maxMute               = 7 * 24 * time.Hour
	maxBackoff            = 30 * time.Second
	// getMeTimeout bounds one getMe call.
	getMeTimeout = 10 * time.Second
	// identifyRetryFirst/Max bound the backoff between getMe retries after a
	// failure (retried on the next successful poll once due).
	identifyRetryFirst = 15 * time.Second
	identifyRetryCap   = 5 * time.Minute
	// maxWarnedChats caps the set of non-allowlisted chats already warned
	// about (each is logged once).
	maxWarnedChats = 32
	// telegramServiceUserID is the account Telegram uses for posts
	// auto-forwarded from a linked channel into its discussion group.
	telegramServiceUserID = 777000
	// maxConcurrentCommands bounds concurrent AI re-analyses (/incident).
	maxConcurrentCommands = 2
	// maxQueuedAnalyses bounds /incident requests waiting for a slot.
	maxQueuedAnalyses = 4
	// StaleSlack: on startup, updates sent before (start - StaleSlack) are
	// acknowledged but not executed (avoid replaying a stale /mute etc.).
	StaleSlack         = 60 * time.Second
	maxEvidenceInReply = 15
	replyTimeout       = 15 * time.Second

	analysisQueuedText = "분석 대기 중… 진행 중인 분석이 끝나면 시작합니다."
	analysisBusyText   = "분석 요청이 많습니다. 잠시 후 다시 시도하세요."
)

// Updater is the getUpdates source (notify.Telegram implements it).
type Updater interface {
	GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]notify.Update, error)
}

// SelfGetter returns the bot's own account (notify.Telegram implements it).
type SelfGetter interface {
	GetMe(ctx context.Context) (notify.BotUser, error)
}

// Reanalyzer re-runs AI analysis on a stored incident context
// (incident.Manager implements it). On analysis failure it returns the loaded
// context together with the error.
type Reanalyzer interface {
	Reanalyze(ctx context.Context, id int64) (domain.Analysis, domain.IncidentContext, error)
}

// Store is the part of domain.Store the bot uses (*storage.SQLite
// implements it).
type Store interface {
	GetIncident(ctx context.Context, id int64) (domain.Incident, error) // domain.ErrNotFound if missing
	SaveResolution(ctx context.Context, r domain.Resolution) error
}

// TargetStatus is the current state of one target for /status.
type TargetStatus struct {
	Name     string
	Type     string
	Up       *bool           // nil = unknown / no liveness
	LastSeen time.Time       // last successful collection
	Metrics  []domain.Metric // a few headline metrics (rendered as given)
}

// Status is what /status reports.
type Status struct {
	Active  []domain.AlertEvent // currently firing alerts
	Open    []domain.Incident   // open incidents
	Targets []TargetStatus
}

// StatusSource returns the current status (wired in cmd/tersewatch).
type StatusSource func(ctx context.Context) (Status, error)

// Deps are the Bot's dependencies.
type Deps struct {
	Updates Updater
	// Me is asked at Run start for the bot's username, so commands
	// addressed to another bot (/mute@OtherBot) are ignored. When it fails
	// it is asked again before handling a later successful poll (backoff
	// 15s doubling to 5m); until then, or when Me is nil, only bare
	// commands are accepted (any /cmd@name is ignored).
	Me         SelfGetter
	Notifier   domain.Notifier // replies (never muted)
	Store      Store
	Reanalyzer Reanalyzer
	Status     StatusSource // optional
	Mute       *notify.Mute
	// Targets are the configured target names: /mute <target> accepts only
	// these.
	Targets []string
	// Location renders mute end times (the report timezone); nil keeps the
	// clock's zone (daemon local).
	Location       *time.Location
	AllowedChatIDs []int64
	// AllowedUserIDs, when non-empty, additionally restricts commands to
	// these Telegram user IDs (message.from.id); a message without a sender
	// is then ignored. Empty = any member of an allowed chat.
	AllowedUserIDs []int64
	PollTimeout    time.Duration // default 25s
	CommandTimeout time.Duration // default 120s
	Now            func() time.Time
	Logger         *slog.Logger
}

// Bot handles Telegram commands.
type Bot struct {
	d       Deps
	log     *slog.Logger
	allowed map[int64]bool
	users   map[int64]bool         // nil = no per-user restriction
	targets map[string]bool        // configured target names (/mute <target>)
	sem     chan struct{}          // AI re-analysis slots
	queued  atomic.Int32           // AI requests waiting for a slot
	self    atomic.Pointer[string] // own username (getMe); nil = unknown
	wg      sync.WaitGroup

	// getMe retry state, used only by the Run goroutine.
	identifyAt   time.Time     // earliest next getMe after a failure
	identifyWait time.Duration // current retry backoff

	warnMu sync.Mutex
	warned map[int64]bool // non-allowlisted chats already warned about (guarded by warnMu)
}

// New builds a Bot.
func New(d Deps) *Bot {
	if d.PollTimeout <= 0 {
		d.PollTimeout = defaultPollTimeout
	}
	if d.CommandTimeout <= 0 {
		d.CommandTimeout = defaultCommandTimeout
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	allowed := map[int64]bool{}
	for _, id := range d.AllowedChatIDs {
		allowed[id] = true
	}
	var users map[int64]bool
	if len(d.AllowedUserIDs) > 0 {
		users = make(map[int64]bool, len(d.AllowedUserIDs))
		for _, id := range d.AllowedUserIDs {
			users[id] = true
		}
	}
	targets := make(map[string]bool, len(d.Targets))
	for _, t := range d.Targets {
		targets[t] = true
	}
	return &Bot{d: d, log: d.Logger, allowed: allowed, users: users, targets: targets, sem: make(chan struct{}, maxConcurrentCommands)}
}

// permitted reports whether u may be processed: it comes from an allowed
// chat, was not sent by a bot and, when a user allowlist is configured, its
// sender is on it (a message without a sender then fails).
func (b *Bot) permitted(u notify.Update) bool {
	if !b.allowed[u.ChatID] || u.FromBot {
		return false
	}
	// Channel posts and linked-channel auto-forwards: whoever can post in
	// the channel is not necessarily a trusted member of the chat.
	if u.SenderChat || u.AutoForward || u.UserID == telegramServiceUserID {
		return false
	}
	if b.users != nil && (u.UserID == 0 || !b.users[u.UserID]) {
		return false
	}
	return true
}

// ChatIDsFrom returns the allowlist from a Telegram config (AllowedChatIDs,
// falling back to ChatIDs).
func ChatIDsFrom(cfg config.TelegramConfig) []int64 {
	if len(cfg.AllowedChatIDs) > 0 {
		return cfg.AllowedChatIDs
	}
	return cfg.ChatIDs
}

// TargetNames returns the configured target names (for Deps.Targets).
func TargetNames(ts []config.Target) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out
}

// UserIDsFrom returns the optional per-user allowlist from a Telegram config
// (empty = no per-user restriction).
func UserIDsFrom(cfg config.TelegramConfig) []int64 {
	return cfg.AllowedUserIDs
}

// Run long-polls getUpdates until ctx is done, then waits for in-flight
// commands. Poll errors back off exponentially (1s..30s).
func (b *Bot) Run(ctx context.Context) error {
	defer b.wg.Wait()
	b.identify(ctx)
	var offset int64
	staleBefore := b.d.Now().Add(-StaleSlack)
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		ups, err := b.d.Updates.GetUpdates(ctx, offset, b.d.PollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			b.log.Warn("telegram getUpdates failed", "err", err, "retry_in", backoff)
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil
			case <-t.C:
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = time.Second
		b.retryIdentify(ctx)
		for _, u := range ups {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if !u.Date.IsZero() && u.Date.Before(staleBefore) {
				b.log.Info("skipping stale telegram update queued before start", "update_id", u.UpdateID)
				continue
			}
			b.dispatch(ctx, u)
		}
	}
}

// identify asks Deps.Me for the bot's username (bounded by getMeTimeout)
// and logs the bot's group privacy mode once it is known. On failure only
// bare commands are accepted until a retry succeeds (retryIdentify).
func (b *Bot) identify(ctx context.Context) {
	if b.d.Me == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, getMeTimeout)
	defer cancel()
	me, err := b.d.Me.GetMe(ctx)
	if err != nil || me.Username == "" {
		if err == nil {
			err = errors.New("empty username")
		}
		b.identifyWait = min(max(b.identifyWait*2, identifyRetryFirst), identifyRetryCap)
		b.identifyAt = b.d.Now().Add(b.identifyWait)
		b.log.Warn("telegram getMe failed; commands addressed with @botname are ignored until it succeeds",
			"err", err, "retry_in", b.identifyWait)
		return
	}
	name := me.Username
	b.self.Store(&name)
	b.log.Info("telegram bot identified", "username", name, "can_read_all_group_messages", me.CanReadAllGroupMessages)
	if !me.CanReadAllGroupMessages {
		b.log.Warn("telegram bot privacy mode is on: in groups only commands (/cmd, /cmd@"+name+") and replies to the bot's messages reach it; "+
			"free text such as \"#42 더 자세히\" works only as a reply to an alert. Use /cmd@"+name+" in groups with other bots, "+
			"or turn privacy mode off with @BotFather (/setprivacy) and re-add the bot to the group", "username", name)
	}
}

// retryIdentify retries a failed getMe once its backoff is due (Run
// goroutine only, after a successful poll: the API is reachable again).
func (b *Bot) retryIdentify(ctx context.Context) {
	if b.d.Me == nil || b.self.Load() != nil || b.d.Now().Before(b.identifyAt) {
		return
	}
	b.identify(ctx)
}

// warnUnknownChat logs, once per chat (at most maxWarnedChats), that a
// command came from a chat that is not allowlisted. The message text is
// never logged.
func (b *Bot) warnUnknownChat(u notify.Update) {
	if u.ChatID == 0 || b.allowed[u.ChatID] || u.FromBot || !looksLikeCommand(u.Text) {
		return
	}
	b.warnMu.Lock()
	if b.warned[u.ChatID] || len(b.warned) >= maxWarnedChats {
		b.warnMu.Unlock()
		return
	}
	if b.warned == nil {
		b.warned = map[int64]bool{}
	}
	b.warned[u.ChatID] = true
	b.warnMu.Unlock()
	b.log.Warn("ignoring commands from a chat that is not allowlisted; add its id to telegram.allowed_chat_ids "+
		"(or telegram.chat_ids when allowed_chat_ids is empty) if it should be accepted", "chat_id", u.ChatID)
}

// looksLikeCommand reports whether text is a bot command or an "#<id>"
// request (only used to decide whether to warn; never logged).
func looksLikeCommand(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "/") || (strings.HasPrefix(t, "#") && len(t) > 1 && t[1] >= '0' && t[1] <= '9')
}

// addressedToMe reports whether a command's @name suffix ("" = none) names
// this bot (case-insensitive). With an unknown own username only bare
// commands are addressed to it.
func (b *Bot) addressedToMe(name string) bool {
	if name == "" {
		return true
	}
	self := b.self.Load()
	return self != nil && strings.EqualFold(name, *self)
}

// dispatch handles an update asynchronously, after the allowlist check. It
// never blocks the poll loop. Quick commands (/status, /mute, /unmute,
// /resolve, /help ...) run at once and never wait behind AI re-analyses. An
// AI command (/incident, "#42") takes one of maxConcurrentCommands slots;
// when all are busy it replies analysisQueuedText and waits for a slot in its
// own goroutine (at most maxQueuedAnalyses waiting, beyond that it replies
// analysisBusyText and drops the request).
func (b *Bot) dispatch(ctx context.Context, u notify.Update) {
	if !b.permitted(u) {
		b.warnUnknownChat(u)
		b.log.Debug("ignoring update from non-allowlisted chat or user", "chat_id", u.ChatID, "user_id", u.UserID, "from_bot", u.FromBot)
		return
	}
	b.wg.Add(1)
	if !b.isAnalysisCommand(u.Text) {
		go func() {
			defer b.wg.Done()
			b.HandleUpdate(ctx, u)
		}()
		return
	}
	go func() {
		defer b.wg.Done()
		if !b.acquireAnalysis(ctx, u) {
			return
		}
		defer func() { <-b.sem }()
		b.HandleUpdate(ctx, u)
	}()
}

// acquireAnalysis takes an analysis slot, telling the user when the request
// has to wait. It reports false when the request is dropped (queue full or
// ctx done).
func (b *Bot) acquireAnalysis(ctx context.Context, u notify.Update) bool {
	select {
	case b.sem <- struct{}{}:
		return true
	default:
	}
	if b.queued.Add(1) > maxQueuedAnalyses {
		b.queued.Add(-1)
		b.reply(ctx, u, analysisBusyText)
		return false
	}
	defer b.queued.Add(-1)
	b.reply(ctx, u, analysisQueuedText)
	select {
	case b.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// isAnalysisCommand reports whether text asks this bot for an AI
// re-analysis (/incident or "#42 ..."), the only commands bounded by the
// semaphore.
func (b *Bot) isAnalysisCommand(text string) bool {
	text = strings.TrimSpace(text)
	if reHashID.MatchString(text) {
		return true
	}
	m := reCommand.FindStringSubmatch(text)
	return m != nil && strings.EqualFold(m[1], "incident") && b.addressedToMe(m[2])
}

var (
	reHashID = regexp.MustCompile(`^#(\d+)\b`)
	// reCommand: 1 = command, 2 = @botname (optional), 3 = arguments.
	reCommand = regexp.MustCompile(`^/([A-Za-z_]+)(?:@(\S+))?(?:\s+([\s\S]*))?$`)
)

// HandleUpdate processes one update synchronously. Updates from chats or users
// outside the allowlists, or sent by bots, are ignored without any reply.
func (b *Bot) HandleUpdate(ctx context.Context, u notify.Update) {
	if !b.permitted(u) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, b.d.CommandTimeout)
	defer cancel()
	b.reply(ctx, u, b.handle(ctx, u))
}

// reply answers u with text ("" sends nothing). It is bounded by
// replyTimeout and still runs when ctx is done.
func (b *Bot) reply(ctx context.Context, u notify.Update, text string) {
	if text == "" {
		return
	}
	msg := domain.AlertMessage{Kind: domain.MsgReply, Text: text, ChatID: u.ChatID, ReplyTo: u.MessageID}
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), replyTimeout)
	defer scancel()
	if err := b.d.Notifier.Send(sctx, msg); err != nil {
		b.log.Warn("bot reply failed", "chat_id", u.ChatID, "err", err)
	}
}

func (b *Bot) handle(ctx context.Context, u notify.Update) string {
	text := strings.TrimSpace(u.Text)
	if m := reHashID.FindStringSubmatch(text); m != nil {
		return b.cmdIncident(ctx, m[1])
	}
	m := reCommand.FindStringSubmatch(text)
	if m == nil {
		return "" // ordinary chat text: stay quiet
	}
	if !b.addressedToMe(m[2]) {
		return "" // /cmd@OtherBot: meant for another bot
	}
	cmd := strings.ToLower(m[1])
	args := strings.TrimSpace(m[3])
	switch cmd {
	case "status":
		return b.cmdStatus(ctx)
	case "incident":
		return b.cmdIncident(ctx, args)
	case "resolve":
		return b.cmdResolve(ctx, u.ChatID, args)
	case "mute":
		return b.cmdMute(args)
	case "unmute":
		return b.cmdUnmute(args)
	case "help", "start":
		return helpText()
	default:
		return "알 수 없는 명령입니다.\n" + helpText()
	}
}

func helpText() string {
	return strings.Join([]string{
		"사용 가능한 명령:",
		"/status — 전체 대상 현재 상태",
		"/incident 42 (또는 #42 더 자세히) — 저장된 증거로 AI 재분석",
		"/resolve 42 <해결 메모> — 해결 방법 기록",
		"/mute 30m — 전체 알림 일시 음소거",
		"/mute main-db 1h — 한 대상만 음소거 (root cause가 그 대상인 인시던트·조기 경보)",
		"/unmute — 전체·대상별 음소거 모두 해제",
		"/unmute main-db — 그 대상 음소거만 해제",
	}, "\n")
}

func parseID(s string) (int64, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// splitFirstWord splits s at its first whitespace (space, tab, newline...):
// the first word and the rest with surrounding whitespace trimmed (internal
// newlines of the rest are kept).
func splitFirstWord(s string) (string, string) {
	s = strings.TrimSpace(s)
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i:])
}

func (b *Bot) cmdIncident(ctx context.Context, args string) string {
	first, _ := splitFirstWord(args)
	id, ok := parseID(first)
	if !ok {
		return "사용법: /incident <번호> (예: /incident 42)"
	}
	if b.d.Reanalyzer == nil {
		return "재분석을 사용할 수 없습니다."
	}
	a, ic, err := b.d.Reanalyzer.Reanalyze(ctx, id)
	if err != nil && ic.Incident.ID == 0 {
		// The stored context could not be loaded (expired, never saved, or
		// a store error). The incident row may still exist.
		return b.incidentWithoutEvidence(ctx, id, err)
	}
	var sb strings.Builder
	sb.WriteString(notify.RenderIncident(ic))
	sb.WriteString("\n\n")
	switch {
	case err != nil:
		b.log.Warn("reanalyze: ai analysis failed", "incident", id, "err", err)
		sb.WriteString("🤖 AI 분석 실패 — 잠시 후 다시 시도하세요.\n\n")
		sb.WriteString(notify.RenderEvidence(ic, maxEvidenceInReply))
	case a.Disabled:
		sb.WriteString("🤖 AI 분석이 비활성화되어 있습니다 (API 키 미설정).\n\n")
		sb.WriteString(notify.RenderEvidence(ic, maxEvidenceInReply))
	default:
		sb.WriteString(notify.RenderAnalysis(a))
	}
	return sb.String()
}

// incidentWithoutEvidence answers /incident when the stored context is
// unavailable: the incident summary if the incident exists, "not found" only
// when the incident itself is missing.
func (b *Bot) incidentWithoutEvidence(ctx context.Context, id int64, loadErr error) string {
	if b.d.Store == nil {
		if errors.Is(loadErr, domain.ErrNotFound) {
			return fmt.Sprintf("인시던트 #%d을(를) 찾을 수 없습니다.", id)
		}
		b.log.Warn("reanalyze failed", "incident", id, "err", loadErr)
		return fmt.Sprintf("인시던트 #%d 조회에 실패했습니다. 잠시 후 다시 시도하세요.", id)
	}
	inc, err := b.d.Store.GetIncident(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Sprintf("인시던트 #%d을(를) 찾을 수 없습니다.", id)
	}
	if err != nil {
		b.log.Warn("reanalyze failed", "incident", id, "err", loadErr, "get_err", err)
		return fmt.Sprintf("인시던트 #%d 조회에 실패했습니다. 잠시 후 다시 시도하세요.", id)
	}
	if !errors.Is(loadErr, domain.ErrNotFound) {
		b.log.Warn("reanalyze: load context failed", "incident", id, "err", loadErr)
	}
	var sb strings.Builder
	sb.WriteString(notify.RenderIncident(domain.IncidentContext{Incident: inc}))
	sb.WriteString("\n\n📭 저장된 증거 없음 (만료되었거나 저장되지 않음) — AI 재분석을 할 수 없습니다.")
	return sb.String()
}

func (b *Bot) cmdResolve(ctx context.Context, chatID int64, args string) string {
	usage := "사용법: /resolve <번호> <해결 메모> (예: /resolve 42 커넥션 풀 20→40)"
	idStr, note := splitFirstWord(args)
	id, ok := parseID(idStr)
	if !ok || note == "" {
		return usage
	}
	if n := utf8.RuneCountInString(note); n > MaxNoteRunes {
		return fmt.Sprintf("메모가 너무 깁니다 (%d자, 최대 %d자).", n, MaxNoteRunes)
	}
	if _, err := b.d.Store.GetIncident(ctx, id); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Sprintf("인시던트 #%d을(를) 찾을 수 없습니다.", id)
		}
		b.log.Warn("resolve: get incident failed", "incident", id, "err", err)
		return "저장소 조회에 실패했습니다. 잠시 후 다시 시도하세요."
	}
	r := domain.Resolution{IncidentID: id, Note: note, At: b.d.Now(), ChatID: chatID}
	if err := b.d.Store.SaveResolution(ctx, r); err != nil {
		b.log.Warn("resolve: save failed", "incident", id, "err", err)
		return "해결 메모 저장에 실패했습니다. 잠시 후 다시 시도하세요."
	}
	return fmt.Sprintf("📝 #%d 해결 메모를 저장했습니다. 이후 유사 인시던트 알림에 함께 표시됩니다.", id)
}

const (
	muteUsage   = "사용법: /mute 30m 또는 /mute <대상> 1h (예: 10m, 2h, 1d, 30분, 2시간)"
	unmuteUsage = "사용법: /unmute 또는 /unmute <대상>"
)

// now returns the current time in the configured Location (if any).
func (b *Bot) now() time.Time {
	return b.inLoc(b.d.Now())
}

func (b *Bot) inLoc(t time.Time) time.Time {
	if b.d.Location != nil {
		return t.In(b.d.Location)
	}
	return t
}

// koreanUnits maps Korean duration units to ParseDuration suffixes
// ("30분" -> "30m", "1시간30분" -> "1h30m", "2일" -> "2d").
var koreanUnits = strings.NewReplacer("시간", "h", "분", "m", "초", "s", "일", "d")

// parseMuteDuration parses a positive /mute duration (10m, 2h, 1d, 30분...).
func parseMuteDuration(s string) (time.Duration, bool) {
	v, err := config.ParseDuration(koreanUnits.Replace(s))
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// looksLikeDuration reports whether s was meant as a duration (starts with a
// digit), so a malformed one is reported as such and not as a target.
// Configured target names never start with a digit.
func looksLikeDuration(s string) bool {
	return s != "" && s[0] >= '0' && s[0] <= '9'
}

// errUnknownTarget marks a /mute or /unmute target that is not configured.
type errUnknownTarget string

func (e errUnknownTarget) Error() string { return "unknown target " + string(e) }

var errMuteUsage = errors.New("bad /mute arguments")

// maxDurationParts bounds the words of a spaced duration ("1시간 30분").
const maxDurationParts = 3

// parseMuteArgs parses "/mute" arguments: "", "<dur>", "<target>",
// "<target> <dur>" or "<dur> <target>". A word that exactly matches a
// configured target is always the target. A duration may be split by spaces
// ("1시간 30분", "1h 30m"). target "" means every target; a missing duration
// is defaultMute.
func (b *Bot) parseMuteArgs(args string) (string, time.Duration, error) {
	f := strings.Fields(args)
	if len(f) == 0 {
		return "", defaultMute, nil
	}
	target := ""
	switch {
	case b.targets[f[0]]:
		target, f = f[0], f[1:]
	case b.targets[f[len(f)-1]]:
		target, f = f[len(f)-1], f[:len(f)-1]
	}
	if target == "" {
		// No configured target: a word that cannot start a duration names
		// an unknown target.
		for _, w := range f {
			if !looksLikeDuration(w) {
				return "", 0, errUnknownTarget(w)
			}
		}
	}
	if len(f) == 0 {
		return target, defaultMute, nil
	}
	d, ok := parseSpacedDuration(f)
	if !ok {
		return "", 0, errMuteUsage
	}
	return target, d, nil
}

// parseSpacedDuration parses a duration written as up to maxDurationParts
// words ("2h", "1시간 30분", "1d 12h"). Each word must be a valid duration and
// smaller than the one before it, so "1h 2h" is rejected rather than summed.
func parseSpacedDuration(parts []string) (time.Duration, bool) {
	if len(parts) == 0 || len(parts) > maxDurationParts {
		return 0, false
	}
	var total, prev time.Duration
	for i, p := range parts {
		v, ok := parseMuteDuration(p)
		if !ok || (i > 0 && v >= prev) {
			return 0, false
		}
		total += v
		prev = v
	}
	return total, true
}

// unknownTargetText answers an unknown target with the configured ones.
func (b *Bot) unknownTargetText(name string) string {
	names := slices.Sorted(maps.Keys(b.targets))
	if len(names) == 0 {
		return fmt.Sprintf("알 수 없는 대상입니다: %s (설정된 대상이 없습니다)", name)
	}
	return fmt.Sprintf("알 수 없는 대상입니다: %s\n대상: %s", name, strings.Join(names, ", "))
}

func (b *Bot) cmdMute(args string) string {
	if b.d.Mute == nil {
		return "음소거를 사용할 수 없습니다."
	}
	target, d, err := b.parseMuteArgs(args)
	var unknown errUnknownTarget
	switch {
	case errors.As(err, &unknown):
		return b.unknownTargetText(string(unknown))
	case err != nil:
		return muteUsage
	}
	if d > maxMute {
		return fmt.Sprintf("음소거는 최대 %s까지 가능합니다.", notify.FormatDuration(maxMute))
	}
	if target == "" {
		until := b.inLoc(b.d.Mute.MuteFor(d))
		return fmt.Sprintf("🔕 %s 동안 알림을 음소거합니다 (~%s). 해제: /unmute", notify.FormatDuration(d), until.Format("01-02 15:04"))
	}
	until := b.inLoc(b.d.Mute.MuteTarget(target, d))
	return fmt.Sprintf("🔕 %s 알림을 %s 동안 음소거합니다 (~%s).\nroot cause가 %s인 인시던트와 %s 조기 경보만 보류됩니다. 해제: /unmute %s",
		target, notify.FormatDuration(d), until.Format("01-02 15:04"), target, target, target)
}

func (b *Bot) cmdUnmute(args string) string {
	if b.d.Mute == nil {
		return "음소거를 사용할 수 없습니다."
	}
	f := strings.Fields(args)
	switch len(f) {
	case 0:
		active := b.d.Mute.Active()
		b.d.Mute.Unmute()
		if len(active) == 0 {
			return "음소거 중인 알림이 없습니다."
		}
		n := 0
		for _, e := range active {
			if e.Target != "" {
				n++
			}
		}
		if n > 0 {
			return fmt.Sprintf("🔔 알림 음소거를 해제했습니다 (대상별 음소거 %d건 포함).", n)
		}
		return "🔔 알림 음소거를 해제했습니다."
	case 1:
	default:
		return unmuteUsage
	}
	target := f[0]
	if !b.targets[target] {
		return b.unknownTargetText(target)
	}
	text := fmt.Sprintf("%s은(는) 음소거 상태가 아니었습니다.", target)
	if b.d.Mute.UnmuteTarget(target) {
		text = fmt.Sprintf("🔔 %s 음소거를 해제했습니다.", target)
	}
	if muted, until := b.d.Mute.Muted(); muted {
		text += fmt.Sprintf("\n전체 음소거는 계속됩니다 (~%s). 해제: /unmute", b.inLoc(until).Format("01-02 15:04"))
	}
	return text
}

// shortUntil renders a mute end as "15:04" when it falls on now's date,
// else "01-02 15:04" (in now's location).
func shortUntil(until, now time.Time) string {
	until = until.In(now.Location())
	y1, m1, d1 := until.Date()
	y2, m2, d2 := now.Date()
	if y1 == y2 && m1 == m2 && d1 == d2 {
		return until.Format("15:04")
	}
	return until.Format("01-02 15:04")
}

func (b *Bot) cmdStatus(ctx context.Context) string {
	if b.d.Status == nil {
		return "상태 정보를 사용할 수 없습니다."
	}
	st, err := b.d.Status(ctx)
	if err != nil {
		b.log.Warn("status source failed", "err", err)
		return "상태 조회에 실패했습니다. 잠시 후 다시 시도하세요."
	}
	return RenderStatus(st, b.d.Mute, b.now())
}

// RenderStatus renders /status output.
func RenderStatus(st Status, mute *notify.Mute, now time.Time) string {
	var sb strings.Builder
	sb.WriteString("📊 TerseWatch 상태\n")
	for _, e := range mute.Active() {
		name := e.Target
		if name == "" {
			name = "전체 음소거"
		}
		fmt.Fprintf(&sb, "🔕 %s ~%s\n", name, shortUntil(e.Until, now))
	}
	if len(st.Open) > 0 {
		fmt.Fprintf(&sb, "\n진행 중 인시던트 %d건:\n", len(st.Open))
		for _, inc := range st.Open {
			fmt.Fprintf(&sb, "- #%d %s (%s째)\n", inc.ID, notify.RootImpactLine(inc), notify.FormatDuration(now.Sub(inc.StartedAt)))
		}
	}
	if len(st.Active) > 0 {
		fmt.Fprintf(&sb, "\n발생 중 알림 %d건:\n", len(st.Active))
		for _, a := range st.Active {
			sb.WriteString("- " + notify.FormatAlert(a) + "\n")
		}
	} else {
		sb.WriteString("\n발생 중 알림 없음\n")
	}
	if len(st.Targets) > 0 {
		targets := append([]TargetStatus(nil), st.Targets...)
		sort.SliceStable(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
		sb.WriteString("\n대상:\n")
		for _, t := range targets {
			icon := "❔"
			if t.Up != nil {
				icon = "❌"
				if *t.Up {
					icon = "✅"
				}
			}
			line := icon + " " + t.Name
			if !t.LastSeen.IsZero() {
				line += " · " + notify.RelTime(t.LastSeen, now)
			}
			var ms []string
			for i, m := range t.Metrics {
				if i == 3 {
					break
				}
				ms = append(ms, m.Name+" "+notify.FormatValue(m.Value, m.Unit))
			}
			if len(ms) > 0 {
				line += " · " + strings.Join(ms, ", ")
			}
			sb.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}
