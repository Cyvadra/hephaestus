package session

import (
	"fmt"

	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// ResolveCompression implements the session compression-cache validator
// table from the design doc:
//
//  1. CompressionID set, its LastMessageID on the active path -> cache hit,
//     return that Compression unchanged.
//  2. CompressionID set, its LastMessageID off the active path (branch
//     switch) -> look up the most recent Compression for this session whose
//     LastMessageID *is* on the active path; adopt it, or clear the
//     session's compression pointers if none exists. A row that also holds
//     earlier summaries is cut back to those still on the path, so
//     regenerating inside its last range does not lose them.
//  3. CompressionID unset -> no pointer to validate, but still look up the
//     most recent Compression whose LastMessageID is on the active path and
//     adopt it. This is how switching back to a branch re-adopts compression
//     that an earlier switch away cleared.
//
// sess's compression pointers are updated in place and persisted whenever
// case 2 changes them.
func (s *Service) ResolveCompression(sess *store.Session, activePath []store.ChatMessage) (*store.Compression, error) {
	comp, changed, err := s.resolveCompression(*sess, activePath)
	if err != nil {
		return nil, err
	}
	if !changed {
		return comp, nil
	}

	if comp == nil {
		sess.CompressionID = nil
		sess.CompressionLastMessageID = nil
		if err := s.db.Model(sess).Select("CompressionID", "CompressionLastMessageID").Updates(sess).Error; err != nil {
			return nil, fmt.Errorf("session: clear compression pointers for session %d: %w", sess.ID, err)
		}
		return nil, nil
	}

	sess.CompressionID = &comp.ID
	sess.CompressionLastMessageID = &comp.LastMessageID
	if err := s.db.Model(sess).Select("CompressionID", "CompressionLastMessageID").Updates(sess).Error; err != nil {
		return nil, fmt.Errorf("session: adopt compression %d for session %d: %w", comp.ID, sess.ID, err)
	}
	return comp, nil
}

// ResolveCompressionReadOnly returns the compression that applies to
// activePath without mutating sess or the database. Ephemeral callers such
// as side questions use it so a branch switch cannot repair the session's
// cache pointers as a side effect.
func (s *Service) ResolveCompressionReadOnly(sess store.Session, activePath []store.ChatMessage) (*store.Compression, error) {
	comp, _, err := s.resolveCompression(sess, activePath)
	return comp, err
}

// resolveCompression validates the session's cached compression against
// activePath. changed reports whether ResolveCompression would need to
// update the session's pointers (adopt a candidate or clear them).
func (s *Service) resolveCompression(sess store.Session, activePath []store.ChatMessage) (*store.Compression, bool, error) {
	onPath := make(map[uint]bool, len(activePath))
	for _, m := range activePath {
		onPath[m.ID] = true
	}

	if sess.CompressionID != nil && sess.CompressionLastMessageID != nil && onPath[*sess.CompressionLastMessageID] {
		var comp store.Compression
		if err := s.db.First(&comp, *sess.CompressionID).Error; err != nil {
			return nil, false, fmt.Errorf("session: load cached compression %d: %w", *sess.CompressionID, err)
		}
		// The pointer may name a row cut back to its earlier summaries.
		applied, _, err := compressionOnPath(comp, activePath)
		if err != nil {
			return nil, false, err
		}
		if applied != nil {
			return s.newerCoverage(sess.ID, applied, activePath)
		}
	}

	// Cache miss: the active path changed (branch switch), or an earlier
	// switch cleared the pointers. Look for any compression of this session
	// whose coverage still ends on the current active path, preferring the
	// most recent one. The query must run even when CompressionID is nil,
	// because switching back to a branch must re-adopt its compression
	// instead of replaying the full raw history.
	pathIDs := make([]uint, 0, len(activePath))
	for _, m := range activePath {
		pathIDs = append(pathIDs, m.ID)
	}

	var candidates []store.Compression
	if err := s.db.Where("session_id = ? AND last_message_id IN ?", sess.ID, pathIDs).
		Order("created_at DESC").Find(&candidates).Error; err != nil {
		return nil, false, fmt.Errorf("session: query compressions for session %d: %w", sess.ID, err)
	}

	var best *store.Compression
	bestEnd := 0
	if len(candidates) > 0 {
		best = &candidates[0]
		_, end, err := compressionOnPath(*best, activePath)
		if err != nil {
			return nil, false, err
		}
		bestEnd = end
	}
	// A row whose own range left the path may still hold earlier summaries on
	// it. Prefer one only when it is newer and covers more.
	var partial []store.Compression
	query := s.db.Where("session_id = ? AND earlier IS NOT NULL", sess.ID)
	if best != nil {
		query = query.Where("id > ?", best.ID)
	}
	if err := query.Order("id DESC").Find(&partial).Error; err != nil {
		return nil, false, fmt.Errorf("session: query earlier summaries for session %d: %w", sess.ID, err)
	}
	for _, row := range partial {
		applied, end, err := compressionOnPath(row, activePath)
		if err != nil {
			return nil, false, err
		}
		if applied != nil && end > bestEnd {
			best = applied
			break
		}
	}
	// Only a stale pointer needs clearing; nil pointers are already clear.
	return best, best != nil || sess.CompressionID != nil, nil
}

// newerCoverage returns cached, or a row stored after it that covers more of
// path. Another branch can have repointed the session at an older summary of
// the history both share, which must not hide the later one on return.
func (s *Service) newerCoverage(sessionID uint, cached *store.Compression, path []store.ChatMessage) (*store.Compression, bool, error) {
	var newer []store.Compression
	if err := s.db.Where("session_id = ? AND id > ?", sessionID, cached.ID).Order("id DESC").Find(&newer).Error; err != nil {
		return nil, false, fmt.Errorf("session: query newer compressions for session %d: %w", sessionID, err)
	}
	_, bestEnd, err := compressionOnPath(*cached, path)
	if err != nil {
		return nil, false, err
	}
	best := cached
	for _, row := range newer {
		applied, end, err := compressionOnPath(row, path)
		if err != nil {
			return nil, false, err
		}
		if applied != nil && end > bestEnd {
			best, bestEnd = applied, end
		}
	}
	return best, best != cached, nil
}

// compressionOnPath drops the newest summaries of row until the last one ends
// on path, and returns the remaining row with the number of path messages up
// to that end. It returns nil when no summary is left. The result keeps the
// row's identity, so session pointers can refer to it.
func compressionOnPath(row store.Compression, path []store.ChatMessage) (*store.Compression, int, error) {
	position := make(map[uint]int, len(path))
	for i, m := range path {
		position[m.ID] = i + 1
	}
	if end := position[row.LastMessageID]; end > 0 {
		return &row, end, nil
	}
	segments, err := row.Segments()
	if err != nil {
		return nil, 0, fmt.Errorf("session: %w", err)
	}
	for len(segments) > 0 && position[segments[len(segments)-1].LastMessageID] == 0 {
		segments = segments[:len(segments)-1]
	}
	applied, err := store.CompressionFromSegments(row.SessionID, segments)
	if err != nil || applied == nil {
		return nil, 0, err
	}
	applied.ID, applied.CreatedAt = row.ID, row.CreatedAt
	return applied, position[applied.LastMessageID], nil
}

// StoreCompression creates a cache row and immediately makes it the
// session's active compression cache. Compression survives a later failed
// turn because it covers only already-persisted chat history.
func (s *Service) StoreCompression(sessionID, firstMessageID, lastMessageID uint, messages datatypes.JSON) (*store.Compression, error) {
	return s.StoreCompressionRow(&store.Compression{
		SessionID:      sessionID,
		FirstMessageID: firstMessageID,
		LastMessageID:  lastMessageID,
		Messages:       messages,
	})
}

// StoreCompressionRow is StoreCompression for a row built by the caller.
func (s *Service) StoreCompressionRow(row *store.Compression) (*store.Compression, error) {
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(row).Error; err != nil {
			return fmt.Errorf("session: create compression: %w", err)
		}
		if err := tx.Model(&store.Session{}).Where("id = ?", row.SessionID).Updates(map[string]any{
			"compression_id":              row.ID,
			"compression_last_message_id": row.LastMessageID,
		}).Error; err != nil {
			return fmt.Errorf("session: set compression pointers: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return row, nil
}
