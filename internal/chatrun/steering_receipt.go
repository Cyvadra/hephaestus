package chatrun

import (
	"context"
	"errors"
	"fmt"

	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/gorm/clause"
)

// PrepareSteeringFallback persists input before any delivery attempt. A failed
// write releases the claim; a successful write owns it until acceptance.
func (s *Service) PrepareSteeringFallback(sourceRunID uint) (*store.SteeringReceipt, bool, error) {
	var receipt store.SteeringReceipt
	found := s.db.Where("source_run_id = ?", sourceRunID).Limit(1).Find(&receipt)
	if found.Error != nil {
		return nil, false, found.Error
	}
	if found.RowsAffected > 0 {
		if receipt.AcceptedRunID != nil {
			s.steering.Finish(sourceRunID)
		}
		return &receipt, receipt.AcceptedRunID == nil, nil
	}
	source, err := s.Get(sourceRunID)
	if err != nil {
		return nil, false, err
	}
	if !source.Status.IsTerminal() {
		return nil, false, nil
	}
	if source.SubagentRunID != nil {
		return nil, false, nil
	}
	lease, ok := s.steering.Claim(sourceRunID)
	if !ok {
		return nil, false, nil
	}
	receipt = store.SteeringReceipt{SourceRunID: sourceRunID, SessionID: source.SessionID, ProjectID: source.ProjectID, Text: lease.Text}
	created := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
	if created.Error != nil {
		s.steering.Release(lease)
		return nil, false, created.Error
	}
	// The durable receipt is now responsible for redelivery across process exits.
	// Keep the claim until a successor has accepted the durable input.
	if created.RowsAffected == 1 {
		return &receipt, true, nil
	}
	// Another process inserted it first; its row is authoritative.
	if err := s.db.First(&receipt, "source_run_id = ?", sourceRunID).Error; err != nil {
		return nil, false, err
	}
	return &receipt, receipt.AcceptedRunID == nil, nil
}

// AcceptSteeringFallback deduplicates before active-run rejection, under the
// same database session lock used for successor creation. The input is always
// loaded from the source receipt, never trusted from a peer request.
func (s *Service) AcceptSteeringFallback(sourceRunID, sessionID, projectID uint, request map[string]any, execute func(string) Execute) (*store.ChatRun, error) {
	var receipt store.SteeringReceipt
	// The receipt's project_id is a snapshot from when the input was captured;
	// /switch may since have moved the session. Session ownership is the
	// identity check, and startReceiptLocked verifies the session's current
	// project under its lock. Matching the stale project here would fail
	// forever and block every newer receipt in the session.
	if err := s.db.First(&receipt, "source_run_id = ? AND session_id = ?", sourceRunID, sessionID).Error; err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.startReceiptLocked(sessionID, projectID, nil, store.ChatRunMessage, request, nil, execute(receipt.Text), sourceRunID)
	if err == nil {
		s.steering.Finish(sourceRunID)
	}
	return run, err
}

// PendingSteeringFallbacks includes retained input in deployment drain work.
func (s *Service) PendingSteeringFallbacks() (int64, error) {
	var count int64
	err := s.db.Model(&store.SteeringReceipt{}).Where("accepted_run_id IS NULL").Count(&count).Error
	if err != nil {
		return count, err
	}
	// A database preparation failure must not make retained memory invisible
	// to drain accounting. Avoid double-counting already durable receipts.
	unprepared, err := s.unpreparedFallbacks(context.Background())
	return count + int64(len(unprepared)), err
}

// terminalStatuses mirrors store.ChatRunStatus.IsTerminal for queries.
var terminalStatuses = []store.ChatRunStatus{store.ChatRunSucceeded, store.ChatRunFailed, store.ChatRunCancelled, store.ChatRunInterrupted}

// unpreparedFallbacks returns, in one query, the terminal top-level runs
// holding in-memory steering that has no durable receipt yet: the runs
// PrepareSteeringFallback would persist.
func (s *Service) unpreparedFallbacks(ctx context.Context) ([]uint, error) {
	runIDs := s.steering.PendingRuns()
	if len(runIDs) == 0 {
		return nil, nil
	}
	var ids []uint
	err := s.db.WithContext(ctx).Model(&store.ChatRun{}).
		Where("id IN ? AND subagent_run_id IS NULL AND status IN ?", runIDs, terminalStatuses).
		Where("id NOT IN (?)", s.db.Model(&store.SteeringReceipt{}).Select("source_run_id")).
		Order("id").
		Pluck("id", &ids).Error
	return ids, err
}

// RecoverSteeringFallbacks retries a bounded ordered batch. Call from the
// leader's periodic sweep (and while draining); no unkeyed local fallback is
// safe after an ambiguous peer response. The sweep interval provides backoff.
func (s *Service) RecoverSteeringFallbacks(ctx context.Context, deliver func(store.SteeringReceipt) error) error {
	// Retry preparation failures as well as delivery failures.
	unprepared, err := s.unpreparedFallbacks(ctx)
	if err != nil {
		return err
	}
	for _, runID := range unprepared {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, _, err := s.PrepareSteeringFallback(runID); err != nil {
			return err
		}
	}
	// Receipts whose session was deleted can never be accepted; drop them so
	// they neither block drains nor starve newer receipts.
	if err := s.db.WithContext(ctx).Where("accepted_run_id IS NULL AND session_id NOT IN (?)", s.db.Model(&store.Session{}).Select("id")).Delete(&store.SteeringReceipt{}).Error; err != nil {
		return err
	}
	var receipts []store.SteeringReceipt
	if err := s.db.WithContext(ctx).Where("accepted_run_id IS NULL").Order("source_run_id").Limit(100).Find(&receipts).Error; err != nil {
		return err
	}
	var failures []error
	blocked := map[uint]bool{}
	for _, receipt := range receipts {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if blocked[receipt.SessionID] {
			continue
		}
		if err := deliver(receipt); err != nil {
			blocked[receipt.SessionID] = true
			failures = append(failures, fmt.Errorf("steering receipt %d: %w", receipt.SourceRunID, err))
		}
	}
	return errors.Join(failures...)
}
