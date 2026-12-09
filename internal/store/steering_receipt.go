package store

import "time"

// SteeringReceipt is the durable delivery identity of a terminal run's input.
// Acceptance is committed in the same transaction as the successor run.
type SteeringReceipt struct {
	SourceRunID   uint   `gorm:"primaryKey;autoIncrement:false" json:"source_run_id"`
	SessionID     uint   `gorm:"not null;index" json:"session_id"`
	ProjectID     uint   `gorm:"not null" json:"project_id"`
	Text          string `gorm:"not null" json:"text"`
	AcceptedRunID *uint  `json:"accepted_run_id"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}
