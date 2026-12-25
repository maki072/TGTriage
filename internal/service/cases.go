package service

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"tgtriage/internal/ai"
	"tgtriage/internal/domain"
)

// Case memory: cards show how a similar problem was solved before. Personal chats feed it from the
// analysis of every conversation; caseLoop reads what was written before the feature existed and the
// support desk chats, whose messages are analyzed one batch at a time.
const (
	caseCheckEvery  = 30 * time.Minute
	caseCallPause   = 5 * time.Second
	caseQuiet       = time.Hour // a support desk chat is read once it has been silent this long
	caseChunk       = 150       // messages per LLM call
	caseChunkRunes  = 14000
	caseMinMessages = 3
	maxCases        = 3 // shown on a card

	caseCutoffKey = "cases_personal_cutoff" // personal messages above this row id are handled live
)

func (s *TriageService) caseLoop(ctx context.Context) {
	wait := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = caseCheckEvery
		s.collectCases(ctx)
	}
}

func (s *TriageService) collectCases(ctx context.Context) {
	log := s.log.With("job", "cases")
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic in case memory", "panic", r)
		}
	}()
	st := s.settings.Get()
	if len(st.AIChain) == 0 {
		return
	}
	chats, err := s.messages.Chats(ctx)
	if err != nil {
		log.Error("list chats", "err", err)
		return
	}
	cutoff, err := s.caseCutoff(ctx, chats)
	if err != nil {
		log.Error("case cutoff", "err", err)
		return
	}
	for _, c := range chats {
		limit := cutoff
		if domain.IsHelpdeskConnection(c.ConnectionID) {
			if time.Since(c.LastAt) < caseQuiet || !s.helpdeskTriageEnabled(c.ConnectionID, st) {
				continue
			}
			limit = c.LastID
		} else if st.TriagePaused {
			continue
		}
		if err := s.collectChat(ctx, c, limit, log); err != nil {
			log.Warn("collect cases, will continue later", "chat_id", c.ChatID, "err", err)
			return
		}
	}
}

// caseCutoff returns the row id that separates old personal messages from those analyzed live.
func (s *TriageService) caseCutoff(ctx context.Context, chats []domain.ChatActivity) (int64, error) {
	v, err := s.settings.Meta(ctx, caseCutoffKey)
	if err != nil {
		return 0, err
	}
	if v != "" {
		return strconv.ParseInt(v, 10, 64)
	}
	var cutoff int64
	for _, c := range chats {
		cutoff = max(cutoff, c.LastID)
	}
	return cutoff, s.settings.SetMeta(ctx, caseCutoffKey, strconv.FormatInt(cutoff, 10))
}

func (s *TriageService) collectChat(ctx context.Context, c domain.ChatActivity, limit int64, log *slog.Logger) error {
	key := fmt.Sprintf("cases_upto_%s_%d", c.ConnectionID, c.ChatID)
	v, err := s.settings.Meta(ctx, key)
	if err != nil {
		return err
	}
	upto, _ := strconv.ParseInt(v, 10, 64)
	for upto < min(limit, c.LastID) {
		msgs, err := s.messages.After(ctx, c.ConnectionID, c.ChatID, upto, caseChunk)
		if err != nil {
			return err
		}
		for len(msgs) > 0 && msgs[len(msgs)-1].ID > limit {
			msgs = msgs[:len(msgs)-1]
		}
		if len(msgs) == 0 {
			return nil
		}
		msgs = cutChunk(msgs, len(msgs) == caseChunk)
		if in := incoming(msgs); len(msgs) >= caseMinMessages && len(in) > 0 && len(in) < len(msgs) {
			n, err := s.extractCases(ctx, c, msgs)
			if err != nil {
				return err
			}
			log.Info("cases collected", "chat_id", c.ChatID, "messages", len(msgs), "cases", n)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(caseCallPause):
			}
		}
		upto = msgs[len(msgs)-1].ID
		if err := s.settings.SetMeta(ctx, key, strconv.FormatInt(upto, 10)); err != nil {
			return err
		}
	}
	return nil
}

// cutChunk keeps a chunk within the size limit and, when more messages follow, ends it at a pause so
// that a conversation is not split in the middle.
func cutChunk(msgs []domain.Message, more bool) []domain.Message {
	size := 0
	for i, m := range msgs {
		size += len([]rune(m.Text))
		if size > caseChunkRunes && i > 0 {
			msgs, more = msgs[:i], true
			break
		}
	}
	if !more {
		return msgs
	}
	for i := len(msgs) - 1; i > len(msgs)/2; i-- {
		if msgs[i].SentAt.Sub(msgs[i-1].SentAt) > time.Hour {
			return msgs[:i]
		}
	}
	return msgs
}

func (s *TriageService) extractCases(ctx context.Context, c domain.ChatActivity, msgs []domain.Message) (int, error) {
	st, loc := s.settings.Get(), s.settings.Location()
	s.applyBotOverrides(c.ConnectionID, &st)
	callCtx, cancel := context.WithTimeout(ctx, s.runBudget())
	defer cancel()
	var found []ai.PastCase
	_, err := s.runChain(callCtx, st, ai.PastCasesRequest(msgs, loc), s.log.With("job", "cases"), func(text string) error {
		p, err := ai.ParsePastCases(text)
		found = p
		return err
	})
	if err != nil {
		return 0, err
	}
	first, last := msgs[0].SentAt, msgs[len(msgs)-1].SentAt
	for _, p := range found {
		at := last
		if d, err := time.ParseInLocation(time.DateOnly, p.Date, loc); err == nil {
			if d = d.Add(12 * time.Hour); d.After(first.Add(-24*time.Hour)) && d.Before(last) {
				at = d
			}
		}
		if err := s.cases.Save(ctx, &domain.Case{ConnectionID: c.ConnectionID, ChatID: c.ChatID, ContactName: incoming(msgs)[0].SenderName,
			Problem: p.Problem, Cause: p.Cause, Solution: p.Solution, HappenedAt: at}); err != nil {
			return 0, err
		}
	}
	return len(found), nil
}

// SimilarCases returns how problems like this task were solved before: first in the same chat, then in
// others. A support desk ticket only sees cases of its own desk — its card is read by operators who must
// not learn about the owner's other clients.
func (s *TaskService) SimilarCases(ctx context.Context, t *domain.Task) []domain.Case {
	all, err := s.cases.All(ctx)
	if err != nil {
		s.log.Warn("load cases", "err", err)
		return nil
	}
	visible := all[:0]
	for _, c := range all {
		if t.IsHelpdesk() && c.ConnectionID != t.ConnectionID || t.ID != 0 && c.TaskID == t.ID || c.HappenedAt.After(t.CreatedAt) {
			continue
		}
		visible = append(visible, c)
	}
	return similar(t.Title+" "+t.Description, t.ChatID, visible)
}

// Words shared with the problem, weighted by rarity, as a share of the whole problem's weight.
const (
	sameChatScore  = 0.3
	otherChatScore = 0.5
)

// ponytail: a linear scan over word stems; switch to SQLite FTS5 if there are ever many thousands of cases.
func similar(query string, chatID int64, cases []domain.Case) []domain.Case {
	q := stems(query)
	docs := make([]map[string]bool, len(cases))
	df := map[string]int{}
	for i, c := range cases {
		docs[i] = stems(c.Problem)
		for w := range docs[i] {
			df[w]++
		}
	}
	type hit struct {
		c     domain.Case
		score float64
	}
	var hits []hit
	for i, c := range cases {
		var shared, total float64
		n := 0
		for w := range docs[i] {
			idf := math.Log(1 + float64(len(cases))/float64(df[w]))
			total += idf
			if q[w] {
				shared += idf
				n++
			}
		}
		if n == 0 {
			continue
		}
		score := shared / total
		same := c.ChatID == chatID
		if same && score < sameChatScore || !same && (score < otherChatScore || n < 2) {
			continue
		}
		if same {
			score++
		}
		if c.Solution != "" || c.Cause != "" {
			score += 0.2
		}
		hits = append(hits, hit{c, score})
	}
	slices.SortStableFunc(hits, func(a, b hit) int { // stable: equal scores stay newest first
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return 0
	})
	var out []domain.Case
	for _, h := range hits[:min(len(hits), maxCases)] {
		out = append(out, h.c)
	}
	return out
}

var stopWords = wordSet("не", "на", "по", "из", "за", "от", "до", "для", "при", "как", "что", "это", "или", "его", "ее",
	"их", "она", "он", "они", "есть", "нет", "был", "была", "уже", "еще", "после", "через", "под", "над", "без", "со", "во",
	"об", "то", "же", "бы", "ли", "все", "вы", "мы", "работает", "нужно", "надо", "просит", "контакт", "проблема", "ошибка", "помочь")

// stems splits text into word beginnings, a crude stand-in for morphology ("принтера" ~ "принтер").
func stems(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ReplaceAll(strings.ToLower(text), "ё", "е"),
		func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		r := []rune(w)
		if _, stop := stopWords[w]; stop || len(r) < 2 {
			continue
		}
		if len(r) > 5 {
			r = r[:5]
		}
		out[string(r)] = true
	}
	return out
}
