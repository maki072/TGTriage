package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"tgtriage/internal/ai"
	"tgtriage/internal/domain"
	"tgtriage/internal/repository/sqlite"
)

func item(title string, update int64, resolved bool, promise, deadline, cause, solution string) string {
	return fmt.Sprintf(`{"title":%q,"description":"","update_task_id":%d,"resolved":%t,"confidence":0.9,"priority":"medium",
		"category":"bug","promise":%q,"deadline":%q,"cause":%q,"solution":%q}`, title, update, resolved, promise, deadline, cause, solution)
}

func conversationJSON(items ...string) string {
	return `{"analysis":"","message_type":"bug","items":[` + strings.Join(items, ",") + `]}`
}

// say stores a dialogue without starting timers ("me:" marks the owner) and returns the whole-chat batch.
func say(t *testing.T, s *TriageService, store *sqlite.Store, lines ...string) batch {
	t.Helper()
	b := batch{key: chatKey{"biz", 7}}
	for i, l := range lines {
		text, out := strings.CutPrefix(l, "me:")
		m := &domain.Message{ConnectionID: "biz", ChatID: 7, MessageID: 100 + i, SenderID: 7, SenderName: "Татьяна",
			Outgoing: out, Analyzed: out, Text: text, SentAt: time.Now().Add(time.Duration(i-len(lines)) * time.Minute)}
		if _, err := store.Messages.Save(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if b.conv == nil {
			b.conv = &span{from: m.ID}
		}
		if !out {
			b.ids = append(b.ids, m.ID)
		}
	}
	return b
}

func TestConversationSolvedAndPromised(t *testing.T) {
	tomorrow := time.Now().Add(24*time.Hour).Format("2006-01-02") + "T19:00"
	p := &fakeProvider{reqs: make(chan ai.Request, 4), resp: conversationJSON(
		item("Не запускается 1С", 0, true, "", "", "1С не закрыта на ночь", "Перезапустили сеанс"),
		item("Подобрать память", 0, false, "найти память", tomorrow, "", ""))}
	s, store, n := newQuietTestService(t, p)
	ctx := context.Background()
	b := say(t, s, store, "Не запускается программа", "me:подключаюсь", "me:попробуйте", "Зашла", "А память нашли?", "me:завтра вечером поищу")
	if err := s.analyzeConversation(ctx, b); err != nil {
		t.Fatal(err)
	}
	if req := <-p.reqs; !strings.Contains(req.User, "OWNER: завтра вечером поищу") {
		t.Errorf("the model must see the owner's replies:\n%s", req.User)
	}
	got := waitNotice(t, n.created)
	if got.task.Title != "Подобрать память" || !strings.Contains(got.task.Description, "найти память") || !got.silent {
		t.Errorf("want a silent card about the promise, got %+v silent=%v", got.task, got.silent)
	}
	if r := got.task.RemindAt; r == nil || r.In(s.settings.Location()).Hour() != 9 {
		t.Errorf("a promise must be reminded on the morning it is due, got %v", r)
	}
	if len(n.created) != 0 {
		t.Error("a problem solved within the conversation must not produce a card")
	}
	cases, err := store.Cases.All(ctx)
	if err != nil || len(cases) != 1 || cases[0].Solution != "Перезапустили сеанс" || cases[0].TaskID == 0 {
		t.Errorf("the solved problem must be remembered: %+v (%v)", cases, err)
	}
	if pending, _ := store.Messages.Pending(ctx); len(pending) != 0 {
		t.Errorf("messages left unanalyzed: %d", len(pending))
	}
}

func TestConversationClosesItsTask(t *testing.T) {
	p := &fakeProvider{reqs: make(chan ai.Request, 4)}
	s, store, n := newQuietTestService(t, p)
	ctx := context.Background()
	task := &domain.Task{ConnectionID: "biz", ChatID: 7, SenderName: "Татьяна", Title: "Не запускается 1С",
		Priority: domain.PriorityMedium, Category: domain.CategoryBug, Status: domain.StatusNew}
	if err := store.Tasks.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	p.resp = conversationJSON(item("Не запускается 1С", task.ID, true, "", "", "", "Обновили базу"))
	if err := s.analyzeConversation(ctx, say(t, s, store, "me:обновил базу, пробуйте", "работает")); err != nil {
		t.Fatal(err)
	}
	if got := waitNotice(t, n.resolved); got.task.ID != task.ID || !got.silent {
		t.Errorf("want a silent notice about task %d, got %+v", task.ID, got)
	}
	if got, _ := store.Tasks.Get(ctx, task.ID); got.Status != domain.StatusDone || got.ClosedAt == nil {
		t.Errorf("task must be closed: %+v", got)
	}
	// the case of a task is replaced, not duplicated
	if err := store.Cases.Save(ctx, &domain.Case{ConnectionID: "biz", ChatID: 7, TaskID: task.ID, Problem: "x"}); err != nil {
		t.Fatal(err)
	}
	if cases, _ := store.Cases.All(ctx); len(cases) != 1 || cases[0].Problem != "x" {
		t.Errorf("want one case per task, got %+v", cases)
	}
}

func TestConversationWithoutTheModel(t *testing.T) {
	p := &fakeProvider{reqs: make(chan ai.Request, 4), resp: conversationJSON()}
	s, store, n := newQuietTestService(t, p)
	if _, err := s.settings.Update(context.Background(), func(st *domain.Settings) { st.NoisePrefilter = true }); err != nil {
		t.Fatal(err)
	}
	if err := s.analyzeConversation(context.Background(), say(t, s, store, "спасибо", "me:не за что")); err != nil {
		t.Fatal(err)
	}
	if err := s.analyze(context.Background(), batch{key: chatKey{"biz", 7}, ids: say(t, s, store, "", "", "[фото]", "[файл счет.pdf]").ids[2:]}, s.log); err != nil {
		t.Fatal(err)
	}
	if got := waitNotice(t, n.created).task; !strings.Contains(got.Title, "[фото]") {
		t.Errorf("unanswered pictures must not be lost: %+v", got)
	}
	if len(p.reqs) != 0 {
		t.Error("neither thanks nor bare pictures are worth an LLM call")
	}
}

func TestOwnerReplyHoldsBackTheEarlyCard(t *testing.T) {
	p := &fakeProvider{reqs: make(chan ai.Request, 4), resp: forwardTaskJSON}
	s, _, n := newQuietTestService(t, p)
	ctx := context.Background()
	msg := func(id int, out bool, text string) *domain.Message {
		return &domain.Message{ConnectionID: "biz", ChatID: 7, MessageID: id, SenderID: 7, SenderName: "Иван", Outgoing: out, Text: text, SentAt: time.Now()}
	}
	if err := s.OnIncoming(ctx, msg(1, false, "Не открывается 1С")); err != nil {
		t.Fatal(err)
	}
	if err := s.OnOutgoing(ctx, msg(2, true, "сейчас гляну")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // the early card was due after 1s
	if len(n.created) != 0 || len(p.reqs) != 0 {
		t.Fatal("the owner is answering: the model must stay silent until the conversation ends")
	}
	key := chatKey{"biz", 7}
	s.mu.Lock()
	c := s.convs[key]
	s.mu.Unlock()
	if c == nil || !c.replied || len(c.pending) != 1 {
		t.Fatalf("the conversation must keep going: %+v", c)
	}
	p.resp = conversationJSON(item("Починить 1С", 0, false, "", "", "", ""))
	s.conversationOver(key, c, c.last)
	if got := waitNotice(t, n.created).task; got.Title != "Починить 1С" {
		t.Errorf("unexpected card %+v", got)
	}
}

func TestPromiseReminder(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, loc)
	for _, c := range []struct{ due, want time.Time }{
		{time.Date(2026, 12, 28, 23, 59, 0, 0, loc), time.Date(2026, 12, 28, 9, 0, 0, 0, loc)},
		{time.Date(2026, 12, 25, 19, 0, 0, 0, loc), time.Date(2026, 12, 25, 18, 0, 0, 0, loc)},
		{time.Date(2026, 12, 25, 14, 30, 0, 0, loc), time.Time{}},
	} {
		got := promiseReminder(c.due, now, loc)
		if c.want.IsZero() != (got == nil) || got != nil && !got.Equal(c.want) {
			t.Errorf("due %v: got %v want %v", c.due, got, c.want)
		}
	}
}

func TestSimilarCases(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	cases := []domain.Case{
		{ID: 1, ChatID: 7, Problem: "Не запускается программа 1С", Solution: "закрыть зависший сеанс", HappenedAt: at},
		{ID: 2, ChatID: 8, Problem: "Не запускается 1С после обновления", Cause: "обновление", HappenedAt: at},
		{ID: 3, ChatID: 7, Problem: "Принтер не печатает", HappenedAt: at},
		{ID: 4, ChatID: 9, Problem: "Продлить ЭЦП", HappenedAt: at},
	}
	got := similar("У Татьяны снова не запускается 1С", 7, cases)
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 2 {
		t.Errorf("want case 1 (same chat) then 2, got %+v", got)
	}
	if got := similar("Выставить счёт", 7, cases); len(got) != 0 {
		t.Errorf("nothing similar, got %+v", got)
	}
}

func TestSimilarCasesOfOtherClientsStayHiddenFromOperators(t *testing.T) {
	s, store, _ := newQuietTestService(t, &fakeProvider{reqs: make(chan ai.Request, 1)})
	ctx := context.Background()
	for _, conn := range []string{"biz", "helpdesk:1", "helpdesk:2"} {
		if err := store.Cases.Save(ctx, &domain.Case{ConnectionID: conn, ChatID: 5, Problem: "Не открывается Nextcloud", HappenedAt: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	tasks := NewTaskService(store.Tasks, store.Messages, store.Analyses, store.Cases, s.conns, s.settings, nil, s.log)
	ticket := &domain.Task{ConnectionID: "helpdesk:1", ChatID: 5, Title: "Не открывается Nextcloud", CreatedAt: time.Now()}
	if got := tasks.SimilarCases(ctx, ticket); len(got) != 1 || got[0].ConnectionID != "helpdesk:1" {
		t.Errorf("a ticket must only show cases of its own desk, got %+v", got)
	}
	ticket.ConnectionID = "biz"
	if got := tasks.SimilarCases(ctx, ticket); len(got) != 3 {
		t.Errorf("the owner sees all cases, got %+v", got)
	}
}

func TestCollectCasesReadsOldMessagesOnce(t *testing.T) {
	p := &fakeProvider{reqs: make(chan ai.Request, 4),
		resp: `{"cases":[{"date":"2020-01-01","problem":"Не печатает принтер","cause":"","solution":"Переустановили драйвер"}]}`}
	s, store, _ := newQuietTestService(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	say(t, s, store, "не печатает принтер", "me:переустановил драйвер", "печатает, спасибо")
	s.collectCases(ctx)
	s.collectCases(ctx)
	if len(p.reqs) != 1 {
		t.Errorf("want one call for the old messages, got %d", len(p.reqs))
	}
	if cases, _ := store.Cases.All(ctx); len(cases) != 1 || cases[0].HappenedAt.Year() == 2020 {
		t.Errorf("want one case dated within the conversation, got %+v", cases)
	}
}
