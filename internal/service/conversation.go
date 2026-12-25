package service

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"tgtriage/internal/ai"
	"tgtriage/internal/domain"
)

// Personal chats are analyzed per conversation, not per message: while the owner and the contact are
// writing, the LLM stays silent; once the chat has been quiet for ConversationMinutes, one call reads the
// whole conversation, the owner's replies included. Only when the owner does not answer within
// FirstCardMinutes does an early call open a card without waiting for the end.
//
// ponytail: live conversations are kept in memory; after a restart unanalyzed messages are recovered,
// but the closing analysis of a conversation whose card was already sent is lost.
const (
	maxConversation     = 3 * time.Hour // a longer one is analyzed in parts
	maxConversationMsgs = 200
	maxEarlyCards       = 2
	closeConfidence     = 0.8 // a wrong close is worse than a missed one
)

type conversation struct {
	from        int64   // row id of the first message
	pending     []int64 // incoming messages not analyzed yet
	last        int64   // row id of the last message
	cardThrough int64   // messages up to here were seen by the last early analysis
	cards       int
	replied     bool // the owner wrote in it
	started     time.Time
	card, quiet *time.Timer
}

// span tells the worker to analyze a whole conversation rather than a batch of incoming messages.
type span struct {
	from        int64
	cardThrough int64
}

// converse records a message of a personal chat in its live conversation, starting one if needed.
func (s *TriageService) converse(key chatKey, m *domain.Message, st domain.Settings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.convs[key]
	if c == nil {
		c = &conversation{from: m.ID, started: time.Now()}
		s.convs[key] = c
	}
	c.last = m.ID
	if m.Outgoing {
		c.replied = true
		if c.card != nil {
			c.card.Stop()
			c.card = nil
		}
	} else {
		c.pending = append(c.pending, m.ID)
		if !c.replied && c.card == nil && c.cards < maxEarlyCards {
			wait := max(time.Duration(st.FirstCardMinutes)*time.Minute, time.Duration(st.DebounceSeconds)*time.Second)
			var timer *time.Timer
			timer = time.AfterFunc(wait, func() { s.earlyCard(key, c, &timer) })
			c.card = timer
		}
	}
	if c.quiet != nil {
		c.quiet.Stop()
	}
	wait := min(time.Duration(st.ConversationMinutes)*time.Minute, maxConversation-time.Since(c.started))
	last := c.last
	c.quiet = time.AfterFunc(max(wait, 0), func() { s.conversationOver(key, c, last) })
}

func (s *TriageService) earlyCard(key chatKey, c *conversation, timer **time.Timer) {
	s.mu.Lock()
	if s.convs[key] != c || c.replied || c.card != *timer || len(c.pending) == 0 {
		s.mu.Unlock()
		return
	}
	ids := c.pending
	c.pending, c.card, c.cardThrough = nil, nil, c.last
	c.cards++
	s.mu.Unlock()
	s.enqueue(batch{key: key, ids: ids})
}

func (s *TriageService) conversationOver(key chatKey, c *conversation, last int64) {
	s.mu.Lock()
	if s.convs[key] != c || c.last != last {
		s.mu.Unlock()
		return
	}
	delete(s.convs, key)
	if c.card != nil {
		c.card.Stop()
	}
	ids, sp := c.pending, &span{from: c.from, cardThrough: c.cardThrough}
	s.mu.Unlock()
	if last > sp.cardThrough { // otherwise the early analysis saw everything
		s.enqueue(batch{key: key, ids: ids, conv: sp})
	}
}

// continues reports whether an outgoing message belongs to something worth analyzing: a live
// conversation or a chat with an open task. The owner's other messages are only context.
func (s *TriageService) continues(ctx context.Context, key chatKey) bool {
	s.mu.Lock()
	live := s.convs[key] != nil
	s.mu.Unlock()
	if live {
		return true
	}
	open, err := s.openTasks(ctx, key)
	return err == nil && len(open) > 0
}

func (s *TriageService) openTasks(ctx context.Context, key chatKey) ([]domain.Task, error) {
	open, _, err := s.tasks.List(ctx, domain.TaskFilter{
		Statuses: []domain.TaskStatus{domain.StatusNew, domain.StatusInProgress, domain.StatusSnoozed},
		Scope:    domain.ScopePersonal, ChatID: key.chatID, Limit: 10,
	})
	return open, err
}

var reMedia = regexp.MustCompile(`^(?:\[(?:фото|видео|видеосообщение|аудио|GIF|голосовое сообщение[^\]]*|файл[^\]]*|стикер[^\]]*)\]\s*)+$`)

// isMediaOnly reports whether the messages carry no text at all: the model cannot see pictures and
// would only make something up.
func isMediaOnly(msgs []domain.Message) bool {
	for _, m := range msgs {
		if !reMedia.MatchString(strings.TrimSpace(m.Text)) {
			return false
		}
	}
	return len(msgs) > 0
}

// loadConversation returns the conversation starting at row id from and the messages before it. The
// owner's messages right before it are part of it: they are what the contact is answering.
func (s *TriageService) loadConversation(ctx context.Context, key chatKey, from int64, contextN int) (before, conv []domain.Message, err error) {
	all, err := s.messages.History(ctx, key.connID, key.chatID, math.MaxInt64, maxConversationMsgs)
	if err != nil {
		return nil, nil, err
	}
	i := 0
	for i < len(all) && all[i].ID < from {
		i++
	}
	if i == len(all) {
		return nil, nil, nil
	}
	for i > 0 && all[i-1].Outgoing && all[i].SentAt.Sub(all[i-1].SentAt) <= time.Hour {
		i--
	}
	return all[max(0, i-contextN):i], all[i:], nil
}

func incoming(msgs []domain.Message) []domain.Message {
	var out []domain.Message
	for _, m := range msgs {
		if !m.Outgoing {
			out = append(out, m)
		}
	}
	return out
}

// smallTalk: the contact only thanked or agreed and the owner said nothing substantial.
func smallTalk(conv []domain.Message) bool {
	for _, m := range conv {
		if m.Outgoing && len([]rune(m.Text)) > 25 || !m.Outgoing && !isNoiseText(m.Text) {
			return false
		}
	}
	return true
}

func (s *TriageService) analyzeConversation(ctx context.Context, b batch) error {
	st := s.settings.Get()
	if len(st.AIChain) == 0 {
		return domain.ErrProviderUnset
	}
	before, conv, err := s.loadConversation(ctx, b.key, b.conv.from, st.ContextMessages)
	if err != nil {
		return err
	}
	if len(conv) == 0 { // everything was deleted meanwhile
		return s.messages.MarkAnalyzed(ctx, b.ids, 0)
	}
	in := incoming(conv)
	open, err := s.openTasks(ctx, b.key)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		if st.NoisePrefilter && smallTalk(conv) {
			return s.recordHeuristicNoise(ctx, b, conv)
		}
		if len(in) == len(conv) && isMediaOnly(in) {
			return s.mediaCard(ctx, b, in)
		}
	}
	closed, _, err := s.tasks.List(ctx, domain.TaskFilter{
		Statuses: []domain.TaskStatus{domain.StatusDone}, Scope: domain.ScopePersonal, ChatID: b.key.chatID, Limit: 5})
	if err != nil {
		return err
	}
	recent := closed[:0]
	for _, t := range closed {
		if t.ClosedAt != nil && !t.ClosedAt.Before(conv[0].SentAt) && !t.IsMerged() {
			recent = append(recent, t)
		}
	}

	contact := s.contactOf(before, conv, open)
	ci := ai.ConversationInput{
		OwnerAbout: st.OwnerAbout, Now: time.Now(), Location: s.settings.Location(), Sensitivity: st.Sensitivity,
		ContactName: contact.SenderName, Context: before, Messages: conv, OpenTasks: open, ClosedTasks: recent,
	}
	if c, err := s.conns.Get(ctx, b.key.connID); err == nil {
		ci.OwnerName = c.UserName
	}
	rec := &domain.AnalysisRecord{ConnectionID: b.key.connID, ChatID: b.key.chatID, InputText: batchText(conv)}
	for _, m := range conv {
		rec.MessageRowIDs = append(rec.MessageRowIDs, m.ID)
	}
	var result *domain.Conversation
	req := ai.Request{System: ai.ConversationSystemPrompt(ci), User: ai.ConversationUserPrompt(ci), Schema: ai.ConversationSchema()}
	log := s.log.With("chat_id", b.key.chatID, "conversation", len(conv))
	started := time.Now()
	res, err := s.runChain(ctx, st, req, log, func(text string) error {
		c, err := ai.ParseConversation(text)
		result = c
		return err
	})
	rec.LatencyMs = time.Since(started).Milliseconds()
	rec.Provider, rec.Model = res.Provider, res.Model
	if res.Resp != nil {
		rec.RawResponse = res.Resp.Text
		if res.Resp.Model != "" {
			rec.Model = res.Resp.Model
		}
	}
	if err != nil {
		rec.Status, rec.Error = domain.AnalysisError, err.Error()
	} else {
		rec.Status, rec.MessageType, rec.IsTask = domain.AnalysisOK, result.MessageType, len(result.Items) > 0
		for _, it := range result.Items {
			rec.Confidence = max(rec.Confidence, it.Confidence)
		}
	}
	if cerr := s.analyses.Create(ctx, rec); cerr != nil {
		return errors.Join(err, cerr)
	}
	if merr := s.messages.MarkAnalyzed(ctx, b.ids, rec.ID); merr != nil {
		return errors.Join(err, merr)
	}
	if err != nil {
		if n, ok := s.notifiers.For(0); ok {
			n.AnalysisFailed(ctx, rec, contact.SenderName)
		}
		return err
	}
	log.Info("conversation analyzed", "provider", rec.Provider, "model", rec.Model, "items", len(result.Items), "latency_ms", rec.LatencyMs)

	a := &applier{s: s, key: b.key, rec: rec, contact: contact, conv: conv, st: st, open: open, closed: recent,
		single: len(result.Items) == 1}
	for _, id := range b.ids {
		for _, m := range in {
			if m.ID == id {
				a.fresh = append(a.fresh, m)
			}
		}
	}
	for _, it := range result.Items[:min(len(result.Items), 5)] {
		if it.Confidence < st.Sensitivity.Threshold() {
			continue
		}
		if err := a.apply(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

// contactOf finds a message (or task) that names the other side of the chat.
func (s *TriageService) contactOf(before, conv []domain.Message, open []domain.Task) domain.Message {
	for _, list := range [][]domain.Message{conv, before} {
		if in := incoming(list); len(in) > 0 {
			return in[0]
		}
	}
	if len(open) > 0 {
		return domain.Message{SenderID: open[0].SenderID, SenderName: open[0].SenderName, SenderUsername: open[0].SenderUsername}
	}
	return domain.Message{SenderID: conv[0].ChatID}
}

// mediaCard opens a card for pictures or files that nobody commented on, without asking the model.
func (s *TriageService) mediaCard(ctx context.Context, b batch, msgs []domain.Message) error {
	if len(b.ids) == 0 {
		return nil
	}
	if err := s.recordHeuristicNoise(ctx, b, msgs); err != nil {
		return err
	}
	first := msgs[0]
	t := &domain.Task{
		ConnectionID: b.key.connID, ChatID: b.key.chatID, SenderID: first.SenderID, SenderName: first.SenderName,
		SenderUsername: first.SenderUsername, SourceMessageIDs: telegramIDs(msgs), SourceText: batchText(msgs),
		Title:    "Посмотреть, что прислали: " + truncate(strings.Join(strings.Fields(batchText(msgs)), " "), 60),
		Priority: domain.PriorityMedium, Category: domain.CategoryOther, Status: domain.StatusNew,
	}
	if err := s.tasks.Create(ctx, t); err != nil {
		return err
	}
	s.notifyTask(ctx, t, true)
	return nil
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// applier turns the items of one analyzed conversation into tasks and remembered cases.
type applier struct {
	s            *TriageService
	key          chatKey
	rec          *domain.AnalysisRecord
	contact      domain.Message
	conv, fresh  []domain.Message // fresh: incoming messages no analysis has seen before
	st           domain.Settings
	open, closed []domain.Task
	single       bool
}

func (a *applier) apply(ctx context.Context, it domain.ConversationItem) error {
	target, wasOpen := a.target(it)
	switch {
	case it.Resolved:
		return a.resolved(ctx, it, target, wasOpen)
	case target != nil && wasOpen:
		return a.update(ctx, it, target)
	case target != nil && it.Promise == "":
		return nil // the owner closed it; without a new promise there is nothing left to do
	}
	return a.create(ctx, it, domain.StatusNew)
}

func (a *applier) target(it domain.ConversationItem) (t *domain.Task, open bool) {
	for i := range a.open {
		if a.open[i].ID == it.UpdateTaskID {
			return &a.open[i], true
		}
	}
	for i := range a.closed {
		if a.closed[i].ID == it.UpdateTaskID {
			return &a.closed[i], false
		}
	}
	if a.single && !it.Resolved {
		// One conversation, one task: the model did not link its only item, but the chat has a live task.
		if t := threadTask(a.open, time.Now(), time.Duration(a.st.ThreadMinutes)*time.Minute); t != nil {
			return t, true
		}
	}
	return nil, false
}

func (a *applier) resolved(ctx context.Context, it domain.ConversationItem, target *domain.Task, wasOpen bool) error {
	if target == nil {
		// Solved before a card was needed: keep it in the history without a notification.
		if err := a.create(ctx, it, domain.StatusDone); err != nil {
			return err
		}
		return nil
	}
	if wasOpen {
		if target.Status == domain.StatusSnoozed || it.Confidence < closeConfidence {
			return a.update(ctx, it, target)
		}
		now := time.Now()
		target.Status, target.PrevStatus, target.ClosedAt = domain.StatusDone, "", &now
		if err := a.s.tasks.Update(ctx, target); err != nil {
			return err
		}
		a.link(ctx, target.ID)
		if n, ok := a.s.notifiers.For(0); ok {
			n.TaskResolved(WithSilent(ctx), target)
		}
	}
	return a.remember(ctx, it, target)
}

// remember saves the solved problem to the case memory.
func (a *applier) remember(ctx context.Context, it domain.ConversationItem, t *domain.Task) error {
	problem := it.Title
	if problem == "" {
		problem = t.Title
	}
	return a.s.cases.Save(ctx, &domain.Case{ConnectionID: a.key.connID, ChatID: a.key.chatID, ContactName: a.contact.SenderName,
		TaskID: t.ID, Problem: problem, Cause: it.Cause, Solution: it.Solution, HappenedAt: a.conv[len(a.conv)-1].SentAt})
}

func (a *applier) update(ctx context.Context, it domain.ConversationItem, t *domain.Task) error {
	loc := a.s.settings.Location()
	old := t.Deadline
	news := it.Description
	if it.Promise != "" {
		news = strings.TrimSpace(news + "\nВы обещали: " + it.Promise)
	}
	d := ai.ParseDeadline(it.Deadline, loc)
	moved := d != nil && (old == nil || !d.Equal(*old))
	if news == "" && !moved {
		return nil
	}
	a.s.merge(t, &domain.Analysis{Description: news, Priority: it.Priority, Deadline: it.Deadline}, a.fresh)
	if it.Promise != "" && moved {
		if t.RemindAt == nil || old != nil && sameTime(t.RemindAt, promiseReminder(*old, time.Now(), loc)) {
			t.RemindAt = promiseReminder(*d, time.Now(), loc)
		}
	}
	if err := a.s.tasks.Update(ctx, t); err != nil {
		return err
	}
	a.link(ctx, t.ID)
	a.s.notifyTask(WithSilent(ctx), t, false)
	return nil
}

func (a *applier) create(ctx context.Context, it domain.ConversationItem, status domain.TaskStatus) error {
	if it.Title == "" {
		return nil
	}
	loc := a.s.settings.Location()
	in := incoming(a.conv)
	t := &domain.Task{
		ConnectionID: a.key.connID, ChatID: a.key.chatID, SenderID: a.contact.SenderID, SenderName: a.contact.SenderName,
		SenderUsername: a.contact.SenderUsername, SourceMessageIDs: telegramIDs(in), SourceText: truncate(batchText(in), 4000),
		Title: it.Title, Description: it.Description, Priority: domain.ParsePriority(it.Priority), Category: domain.ParseCategory(it.Category),
		Deadline: ai.ParseDeadline(it.Deadline, loc), Confidence: it.Confidence, Status: status,
		AnalysisID: a.rec.ID, Provider: a.rec.Provider, Model: a.rec.Model,
	}
	if it.Promise != "" {
		t.Description = strings.TrimSpace(t.Description + "\n\nВы обещали: " + it.Promise)
		if t.Deadline != nil {
			t.RemindAt = promiseReminder(*t.Deadline, time.Now(), loc)
		}
	}
	if status == domain.StatusDone {
		now := time.Now()
		t.ClosedAt, t.RemindAt = &now, nil
	}
	if err := a.s.tasks.Create(ctx, t); err != nil {
		return err
	}
	a.link(ctx, t.ID)
	if status == domain.StatusDone {
		return a.remember(ctx, it, t)
	}
	for _, m := range a.conv {
		if m.Outgoing {
			ctx = WithSilent(ctx) // the owner took part and knows about it
			break
		}
	}
	a.s.notifyTask(ctx, t, true)
	return nil
}

func (a *applier) link(ctx context.Context, taskID int64) {
	if a.rec.TaskID != 0 {
		return
	}
	a.rec.TaskID = taskID
	if err := a.s.analyses.SetTaskID(ctx, a.rec.ID, taskID); err != nil {
		a.s.log.Warn("link analysis to task", "err", err)
	}
}

func sameTime(a, b *time.Time) bool { return a != nil && b != nil && a.Equal(*b) }

// promiseReminder is when to remind of a promise due at d: at 09:00 of that day, or an hour ahead when
// it is due today. Until then the periodic reminder leaves the task alone. nil: too close to matter.
func promiseReminder(d, now time.Time, loc *time.Location) *time.Time {
	d = d.In(loc)
	at := time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, loc)
	if !at.After(now) {
		at = d.Add(-time.Hour)
	}
	if !at.After(now) {
		return nil
	}
	return &at
}

// mediaOnly handles unanswered pictures: they join the open task of the chat or get a plain card.
func (s *TriageService) mediaOnly(ctx context.Context, b batch, live []domain.Message) error {
	open, err := s.openTasks(ctx, b.key)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		return s.recordHeuristicNoise(ctx, b, live)
	}
	return s.mediaCard(ctx, b, live)
}
