package service

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"tgtriage/internal/domain"
)

// SchedulerNotifier delivers scheduled events to the owner.
type SchedulerNotifier interface {
	SnoozeFired(ctx context.Context, t *domain.Task)
	Digest(ctx context.Context, d *Digest)
	// TaskReminder fires a one-off custom reminder set on a task (see TaskService.SetReminder).
	TaskReminder(ctx context.Context, t *domain.Task)
	// PersonalNudge fires a repeated reminder about an open personal-chat task.
	PersonalNudge(ctx context.Context, t *domain.Task)
	// TicketsDigest posts the morning summary of open tickets into the bot's tickets topic (nothing
	// when there are none).
	TicketsDigest(ctx context.Context)
}

// Scheduler runs periodic jobs: snooze reminders, morning digest, history retention, helpdesk
// reminders about unanswered users and database backups.
type Scheduler struct {
	tasks     *TaskService
	settings  *SettingsService
	messages  domain.MessageRepository
	notifiers *BotRegistry[SchedulerNotifier]
	helpdesks *BotRegistry[*HelpdeskService] // one entry per bot with the desk on; optional
	backups   *BackupService                 // optional
	interval  time.Duration
	log       *slog.Logger
}

func NewScheduler(tasks *TaskService, settings *SettingsService, messages domain.MessageRepository,
	notifier SchedulerNotifier, helpdesk *HelpdeskService, backups *BackupService, log *slog.Logger) *Scheduler {
	helpdesks := NewBotRegistry[*HelpdeskService](nil)
	if helpdesk != nil {
		helpdesks.Set(0, helpdesk)
	}
	return &Scheduler{
		tasks: tasks, settings: settings, messages: messages, notifiers: NewBotRegistry(notifier), helpdesks: helpdesks,
		backups: backups, interval: 30 * time.Second, log: log.With("component", "scheduler"),
	}
}

// RegisterBot and UnregisterBot let the bot runtime manager plug an additional bot's
// delivery.Bot/HelpdeskService in and out as it starts and stops, without a restart.
func (s *Scheduler) RegisterBot(botID int64, n SchedulerNotifier, h *HelpdeskService) {
	s.notifiers.Set(botID, n)
	s.helpdesks.Set(botID, h)
}

func (s *Scheduler) UnregisterBot(botID int64) {
	s.notifiers.Unset(botID)
	s.helpdesks.Unset(botID)
}

// Run blocks until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("panic in scheduler", "panic", r)
		}
	}()
	s.wakeSnoozed(ctx)
	s.fireReminders(ctx)
	s.personalNudges(ctx)
	s.digest(ctx)
	s.ticketsDigest(ctx)
	s.cleanup(ctx)
	for _, h := range s.helpdesks.All() {
		h.CheckReminders(ctx)
		s.closeIdleTickets(ctx, h)
	}
	if s.backups != nil {
		s.backups.RunIfDue(ctx)
	}
}

// notifyTask calls fn on the SchedulerNotifier of the bot t belongs to; a task whose bot runtime
// isn't currently live is silently skipped (it's still woken/reminded in the DB either way).
func (s *Scheduler) notifyTask(t *domain.Task, fn func(SchedulerNotifier, *domain.Task)) {
	if n, ok := s.notifiers.For(domain.ParseHelpdeskBotID(t.ConnectionID)); ok {
		fn(n, t)
	}
}

func (s *Scheduler) wakeSnoozed(ctx context.Context) {
	woken, err := s.tasks.WakeSnoozed(ctx)
	if err != nil {
		s.log.Error("wake snoozed", "err", err)
		return
	}
	for i := range woken {
		s.notifyTask(&woken[i], func(n SchedulerNotifier, t *domain.Task) { n.SnoozeFired(ctx, t) })
	}
}

func (s *Scheduler) fireReminders(ctx context.Context) {
	fired, err := s.tasks.WakeReminders(ctx)
	if err != nil {
		s.log.Error("fire reminders", "err", err)
		return
	}
	for i := range fired {
		s.notifyTask(&fired[i], func(n SchedulerNotifier, t *domain.Task) { n.TaskReminder(ctx, t) })
	}
}

func (s *Scheduler) personalNudges(ctx context.Context) {
	minutes := s.settings.Get().PersonalReminderMinutes
	nudged, err := s.tasks.NudgePersonal(ctx, minutes)
	if err != nil {
		s.log.Error("personal nudges", "err", err)
		return
	}
	if n, ok := s.notifiers.For(0); ok {
		for i := range nudged {
			if s.ownerHandling(ctx, &nudged[i], minutes) {
				continue
			}
			n.PersonalNudge(ctx, &nudged[i])
		}
	}
}

// ownerHandling reports whether the owner wrote in the task's chat during the last reminder interval:
// they are answering already, so nagging them about the task would only add noise. The reminder is not
// lost — the task was marked as reminded and comes back after the next interval. Off together with
// the quiet-while-active setting.
func (s *Scheduler) ownerHandling(ctx context.Context, t *domain.Task, minutes int) bool {
	if s.settings.Get().QuietActiveMinutes <= 0 {
		return false
	}
	recent, err := s.messages.History(ctx, t.ConnectionID, t.ChatID, math.MaxInt64, 5)
	if err != nil {
		return false
	}
	return ownerActive(recent, time.Now(), minutes)
}

// digestDue reports whether the morning digest recorded under metaKey is due: it is sent once a day
// within 3 hours after the configured digest time. It marks the day as done before returning true,
// so a failed delivery cannot repeat every tick.
func (s *Scheduler) digestDue(ctx context.Context, metaKey string) bool {
	h, m, err := ParseClock(s.settings.Get().DigestTime)
	if err != nil {
		return false
	}
	loc := s.settings.Location()
	now := time.Now().In(loc)
	target := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, loc)
	if now.Before(target) || now.Sub(target) > 3*time.Hour {
		return false
	}
	today := now.Format(time.DateOnly)
	last, err := s.settings.Meta(ctx, metaKey)
	if err != nil || last == today {
		return false
	}
	if err := s.settings.SetMeta(ctx, metaKey, today); err != nil {
		s.log.Error("save digest mark", "key", metaKey, "err", err)
		return false
	}
	return true
}

// ticketsDigest posts every live desk's open tickets into its tickets topic at the digest time. It
// does not depend on the personal digest switch: the tickets are the operators', not the owner's.
func (s *Scheduler) ticketsDigest(ctx context.Context) {
	for _, h := range s.helpdesks.All() {
		if !h.Active() {
			continue
		}
		if !s.digestDue(ctx, fmt.Sprintf("last_tickets_digest_%d", h.BotDBID())) {
			continue
		}
		if n, ok := s.notifiers.For(h.BotDBID()); ok {
			n.TicketsDigest(ctx)
		}
	}
}

// digest sends the morning digest once a day within 3 hours after the configured time.
func (s *Scheduler) digest(ctx context.Context) {
	if !s.settings.Get().DigestEnabled || !s.digestDue(ctx, "last_digest") {
		return
	}
	d, err := s.tasks.BuildDigest(ctx, domain.ScopeAll, "")
	if err != nil {
		s.log.Error("build digest", "err", err)
		return
	}
	if n, ok := s.notifiers.For(0); ok {
		n.Digest(ctx, d)
	}
}

func (s *Scheduler) cleanup(ctx context.Context) {
	days := s.settings.Get().RetentionDays
	if days <= 0 {
		return
	}
	today := time.Now().In(s.settings.Location()).Format(time.DateOnly)
	if last, err := s.settings.Meta(ctx, "last_cleanup"); err != nil || last == today {
		return
	}
	before := time.Now().AddDate(0, 0, -days)
	n, err := s.messages.DeleteOlderThan(ctx, before)
	if err != nil {
		s.log.Error("cleanup messages", "err", err)
		return
	}
	// DeleteMessagesOlderThan is bot-agnostic (a single hd_messages table), so any one live desk's
	// CleanupMessages call covers every bot; only call it once.
	if hs := s.helpdesks.All(); len(hs) > 0 {
		if _, err := hs[0].CleanupMessages(ctx, before); err != nil {
			s.log.Error("cleanup helpdesk mappings", "err", err)
		}
	}
	_ = s.settings.SetMeta(ctx, "last_cleanup", today)
	if n > 0 {
		s.log.Info("old messages removed", "count", n)
	}
}

// idleTicketClose: a "new" ticket whose user got an answer and stayed silent this long is done.
// ponytail: fixed 24h, make it a setting if operators ask; "in progress"/"snoozed" tickets are never auto-closed.
const idleTicketClose = 24 * time.Hour

func (s *Scheduler) closeIdleTickets(ctx context.Context, h *HelpdeskService) {
	open, _, err := s.tasks.tasks.List(ctx, domain.TaskFilter{
		ConnectionID: domain.HelpdeskConnectionFor(h.BotDBID()), Statuses: []domain.TaskStatus{domain.StatusNew}, Limit: 200,
	})
	if err != nil {
		s.log.Error("idle tickets", "err", err)
		return
	}
	cutoff := time.Now().Add(-idleTicketClose)
	for _, t := range open {
		if t.UpdatedAt.Before(cutoff) && h.QuietSince(ctx, t.ChatID, cutoff) {
			if _, err := s.tasks.SetStatus(ctx, t.ID, domain.StatusDone); err != nil {
				s.log.Warn("close idle ticket", "task_id", t.ID, "err", err)
				continue
			}
			s.log.Info("ticket closed: user silent for a day after the answer", "task_id", t.ID)
		}
	}
}
