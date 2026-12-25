package tgbot

import (
	"context"
	"fmt"
	"strings"

	"tgtriage/internal/domain"
	"tgtriage/internal/service"
)

// TaskCreated implements service.Notifier. Helpdesk tickets go to the operators' group, personal
// tasks to the owner.
func (b *Bot) TaskCreated(ctx context.Context, t *domain.Task) {
	if t.IsHelpdesk() {
		b.publishTicket(ctx, t)
		return
	}
	header := "<b>Новая задача</b>"
	if !t.HasChat() {
		header = "<b>Новая задача из пересланного</b>"
	}
	if err := b.renderTask(ctx, nil, t, header, nil); err != nil {
		b.log.Error("notify task created", "task_id", t.ID, "err", err)
	}
}

// TaskUpdated implements service.Notifier.
func (b *Bot) TaskUpdated(ctx context.Context, t *domain.Task) {
	if t.IsHelpdesk() {
		b.publishTicket(ctx, t)
		return
	}
	if err := b.renderTask(ctx, nil, t, "", nil); err != nil {
		b.log.Error("notify task updated", "task_id", t.ID, "err", err)
	}
}

// TaskChanged implements service.TaskObserver: keeps ticket cards in the group up to date.
func (b *Bot) TaskChanged(ctx context.Context, t *domain.Task) {
	if t.IsHelpdesk() {
		b.publishTicket(ctx, t)
		if t.Status == domain.StatusDone && t.HasChat() {
			b.stopWaitingIfSolved(ctx, t.ChatID)
		}
	}
}

// stopWaitingIfSolved ends the "user is waiting" state (and its reminders) once the user has no open
// ticket left: the operators closed the matter.
func (b *Bot) stopWaitingIfSolved(ctx context.Context, userID int64) {
	open, _, err := b.tasks.List(ctx, domain.TaskFilter{ConnectionID: b.botConn(), ChatID: userID,
		Statuses: []domain.TaskStatus{domain.StatusNew, domain.StatusInProgress, domain.StatusSnoozed}, Limit: 1})
	if err != nil || len(open) > 0 {
		return
	}
	if err := b.helpdesk.ClearAwaiting(ctx, userID); err != nil {
		b.log.Debug("clear waiting after close", "user_id", userID, "err", err)
	}
}

// AnalysisFailed implements service.Notifier.
func (b *Bot) AnalysisFailed(ctx context.Context, rec *domain.AnalysisRecord, contactName string) {
	where := ""
	if domain.IsHelpdeskConnection(rec.ConnectionID) {
		where = " (хелпдеск)"
		if id := domain.ParseHelpdeskBotID(rec.ConnectionID); id != 0 {
			where = fmt.Sprintf(" (хелпдеск, доп. бот #%d)", id)
		}
	}
	text := fmt.Sprintf("<b>Не удалось проанализировать сообщения</b> от %s%s\n\n"+
		"%s · <code>%s</code>\n<code>%s</code>\n\n<blockquote expandable>%s</blockquote>",
		esc(contactName), where, providerTitle(rec.Provider), esc(rec.Model), esc(trunc(rec.Error, 400)), esc(trunc(rec.InputText, 1500)))
	markup := kb(row(cb("Повторить анализ", fmt.Sprintf("ar:%d", rec.ID))), row(cb("Настройки", "st")))
	if err := b.sendText(ctx, text, markup); err != nil {
		b.log.Error("notify analysis failure", "err", err)
	}
}

// ForwardFailed implements service.Notifier. Forwards are not stored, so there is nothing to retry
// from the bot — the owner forwards the messages again.
func (b *Bot) ForwardFailed(ctx context.Context, rec *domain.AnalysisRecord) {
	text := fmt.Sprintf("<b>Не удалось создать задачу из пересланного</b>\n\n"+
		"%s · <code>%s</code>\n<code>%s</code>\n\n<blockquote expandable>%s</blockquote>\n\nПерешлите сообщения ещё раз.",
		providerTitle(rec.Provider), esc(rec.Model), esc(trunc(rec.Error, 400)), esc(trunc(rec.InputText, 1500)))
	if err := b.sendText(ctx, text, kb(row(cb("Настройки", "st")))); err != nil {
		b.log.Error("notify forward failure", "err", err)
	}
}

// SnoozeFired implements service.SchedulerNotifier.
func (b *Bot) SnoozeFired(ctx context.Context, t *domain.Task) {
	if t.IsHelpdesk() {
		b.topicNotice(ctx, t, fmt.Sprintf("<b>Напоминание по тикету #%d</b> · %s", t.ID, esc(trunc(t.Title, 100))))
		return
	}
	if err := b.renderTask(ctx, nil, t, "<b>Напоминание об отложенной задаче</b>", nil); err != nil {
		b.log.Error("notify snooze", "task_id", t.ID, "err", err)
	}
}

// TaskReminder implements service.SchedulerNotifier: a one-off custom reminder set from the Mini App.
func (b *Bot) TaskReminder(ctx context.Context, t *domain.Task) {
	if t.IsHelpdesk() {
		b.topicNotice(ctx, t, fmt.Sprintf("<b>Напоминание по тикету #%d</b> · %s", t.ID, esc(trunc(t.Title, 100))))
		return
	}
	if err := b.renderTask(ctx, nil, t, "<b>Напоминание о задаче</b>", nil); err != nil {
		b.log.Error("notify task reminder", "task_id", t.ID, "err", err)
	}
}

// PersonalNudge implements service.SchedulerNotifier: a repeated reminder about an open personal task.
func (b *Bot) PersonalNudge(ctx context.Context, t *domain.Task) {
	if err := b.renderTask(ctx, nil, t, "<b>Задача всё ещё не закрыта</b>", nil); err != nil {
		b.log.Error("notify personal nudge", "task_id", t.ID, "err", err)
	}
}

// Digest implements service.SchedulerNotifier.
func (b *Bot) Digest(ctx context.Context, d *service.Digest) {
	text, markup := b.digestView(d)
	if err := b.sendText(ctx, text, markup); err != nil {
		b.log.Error("send digest", "err", err)
	}
}

// TaskResolved implements service.Notifier: the conversation shows that a personal task is done.
func (b *Bot) TaskResolved(ctx context.Context, t *domain.Task) {
	text := fmt.Sprintf("<b>Задача #%d закрыта</b> — судя по переписке, вопрос решён\n%s\n<i>%s</i>",
		t.ID, esc(trunc(t.Title, 120)), esc(trunc(t.SenderName, 40)))
	markup := kb(row(cb("Вернуть в работу", fmt.Sprintf("ta:reopen:%d", t.ID)), cb("Открыть", fmt.Sprintf("tv:%d", t.ID))))
	if err := b.sendText(ctx, text, markup); err != nil {
		b.log.Warn("notify task resolved", "task_id", t.ID, "err", err)
	}
}

// casesBlock tells how similar problems were solved before; empty for closed tasks and when there is
// nothing to tell.
func (b *Bot) casesBlock(t *domain.Task) string {
	if !t.Status.IsOpen() {
		return ""
	}
	cases := b.tasks.SimilarCases(context.Background(), t)
	if len(cases) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n<b>Похожее раньше</b>\n")
	for _, c := range cases {
		fmt.Fprintf(&sb, "• %s", c.HappenedAt.In(b.settings.Location()).Format("02.01"))
		if c.ChatID != t.ChatID && c.ContactName != "" {
			fmt.Fprintf(&sb, " · %s", esc(trunc(c.ContactName, 30)))
		}
		fmt.Fprintf(&sb, " — %s", esc(trunc(c.Problem, 80)))
		if c.Cause != "" {
			fmt.Fprintf(&sb, "\n  Причина: %s", esc(trunc(c.Cause, 100)))
		}
		if c.Solution != "" {
			fmt.Fprintf(&sb, "\n  Помогло: %s", esc(trunc(c.Solution, 120)))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}
