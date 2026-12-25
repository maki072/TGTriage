package domain

import (
	"context"
	"time"
)

// Case is a solved problem remembered from a conversation: what was wrong, why and what helped.
// Unlike messages, cases are never cleaned up.
type Case struct {
	ID           int64
	ConnectionID string
	ChatID       int64
	ContactName  string
	TaskID       int64 // 0 when no task was opened for it
	Problem      string
	Cause        string // empty when the conversation does not say
	Solution     string // empty when the conversation does not say
	HappenedAt   time.Time
}

// CaseRepository stores solved cases.
type CaseRepository interface {
	// Save inserts a case; a case of the same task (TaskID > 0) is replaced.
	Save(ctx context.Context, c *Case) error
	All(ctx context.Context) ([]Case, error)
}

// ChatActivity summarizes the stored messages of one chat.
type ChatActivity struct {
	ConnectionID string
	ChatID       int64
	LastID       int64
	LastAt       time.Time
}

// ConversationItem is one matter found in a finished conversation.
type ConversationItem struct {
	Title        string  `json:"title"`
	Description  string  `json:"description"`
	UpdateTaskID int64   `json:"update_task_id"`
	Resolved     bool    `json:"resolved"`
	Confidence   float64 `json:"confidence"`
	Priority     string  `json:"priority"`
	Category     string  `json:"category"`
	Promise      string  `json:"promise"`
	Deadline     string  `json:"deadline"`
	Cause        string  `json:"cause"`
	Solution     string  `json:"solution"`
}

// Conversation is the structured result of analyzing a whole conversation.
type Conversation struct {
	Reasoning   string             `json:"analysis"`
	MessageType string             `json:"message_type"`
	Items       []ConversationItem `json:"items"`
}
