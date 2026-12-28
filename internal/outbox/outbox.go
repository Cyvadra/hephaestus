// Package outbox implements the durable, leased notification outbox shared by
// subagent completion events and late tool completion events: rows are
// claimed with SKIP LOCKED under a lease, then acknowledged in the turn's
// commit transaction or released when the turn fails.
package outbox

import (
	"slices"
	"time"

	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Lease bounds how long a claimed event stays hidden from other claimers when
// its turn never acknowledges or releases it.
const Lease = 5 * time.Minute

// Table is one outbox table. Model is a pointer to its row type, which must
// have id, payload, claimed_at and consumed_at columns; SessionColumn names
// the column holding the delivery session; Prefix leads each notification's
// text, followed by the JSON payload.
type Table struct {
	DB            *gorm.DB
	Model         any
	SessionColumn string
	Prefix        string
	// KindPrefixes overrides Prefix by the row's kind column. Nil means the
	// table has no such column.
	KindPrefixes map[string]string
	// QuietKinds are the kinds that do not start a turn on their own. It
	// requires KindPrefixes.
	QuietKinds []string
}

type row struct {
	ID      uint
	Kind    string
	Payload datatypes.JSON
}

// ClaimNotifications leases unconsumed events for sessionID in durable order.
func (t Table) ClaimNotifications(sessionID uint) ([]agent.Notification, error) {
	var rows []row
	columns := []string{"id", "payload"}
	if t.KindPrefixes != nil {
		columns = append(columns, "kind")
	}
	if err := t.DB.Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		if err := store.ForUpdate(tx.Model(t.Model), "SKIP LOCKED").
			Select(columns).
			Where(t.SessionColumn+" = ? AND consumed_at IS NULL AND (claimed_at IS NULL OR claimed_at < ?)", sessionID, now.Add(-Lease)).
			Order("id").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint, len(rows))
		for i := range rows {
			ids[i] = rows[i].ID
		}
		return tx.Model(t.Model).Where("id IN ? AND consumed_at IS NULL", ids).Update("claimed_at", &now).Error
	}); err != nil {
		return nil, err
	}
	out := make([]agent.Notification, len(rows))
	for i := range rows {
		prefix, ok := t.KindPrefixes[rows[i].Kind]
		if !ok {
			prefix = t.Prefix
		}
		out[i] = agent.Notification{ID: rows[i].ID, Text: prefix + string(rows[i].Payload), Quiet: slices.Contains(t.QuietKinds, rows[i].Kind)}
	}
	return out, nil
}

// AcknowledgeNotificationsTx marks ids consumed inside tx.
func (t Table) AcknowledgeNotificationsTx(tx *gorm.DB, ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now()
	return tx.Model(t.Model).Where("id IN ? AND consumed_at IS NULL", ids).Updates(map[string]any{"consumed_at": &now, "claimed_at": nil}).Error
}

// ReleaseNotifications returns leased ids to the unclaimed pool.
func (t Table) ReleaseNotifications(ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	return t.DB.Model(t.Model).Where("id IN ? AND consumed_at IS NULL", ids).Update("claimed_at", nil).Error
}

// PendingSessionIDs lists sessions with unconsumed events that may start a
// turn.
func (t Table) PendingSessionIDs() ([]uint, error) {
	var ids []uint
	query := t.DB.Model(t.Model).Where("consumed_at IS NULL")
	if len(t.QuietKinds) > 0 {
		query = query.Where("kind NOT IN ?", t.QuietKinds)
	}
	err := query.Distinct().Pluck(t.SessionColumn, &ids).Error
	return ids, err
}
