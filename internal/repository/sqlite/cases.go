package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"tgtriage/internal/domain"
)

// CaseRepo implements domain.CaseRepository.
type CaseRepo struct{ db *sql.DB }

var _ domain.CaseRepository = (*CaseRepo)(nil)

func (r *CaseRepo) Save(ctx context.Context, c *domain.Case) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if c.TaskID > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cases WHERE task_id = ?`, c.TaskID); err != nil {
			return fmt.Errorf("replace case: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO cases
		(connection_id, chat_id, contact_name, task_id, problem, cause, solution, happened_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		c.ConnectionID, c.ChatID, c.ContactName, c.TaskID, c.Problem, c.Cause, c.Solution, toUnix(c.HappenedAt), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("insert case: %w", err)
	}
	if c.ID, err = res.LastInsertId(); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *CaseRepo) All(ctx context.Context) ([]domain.Case, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, connection_id, chat_id, contact_name, task_id, problem, cause, solution, happened_at
		FROM cases ORDER BY happened_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("query cases: %w", err)
	}
	defer rows.Close()
	var out []domain.Case
	for rows.Next() {
		var (
			c  domain.Case
			at int64
		)
		if err := rows.Scan(&c.ID, &c.ConnectionID, &c.ChatID, &c.ContactName, &c.TaskID, &c.Problem, &c.Cause, &c.Solution, &at); err != nil {
			return nil, err
		}
		c.HappenedAt = fromUnix(at)
		out = append(out, c)
	}
	return out, rows.Err()
}
