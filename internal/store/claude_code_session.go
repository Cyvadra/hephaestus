package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ClaudeCodeSession records what a Claude Code session was created with, so
// that resuming it after a restart does not switch provider or model. An
// empty Profile is the setup from the environment.
type ClaudeCodeSession struct {
	SessionID string `gorm:"primaryKey;size:255"`
	Profile   string `gorm:"size:255"`
	Settings  string `gorm:"type:text"`
	Model     string `gorm:"size:255"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// LoadClaudeCodeSession returns a session's record, or nil if it has none.
func LoadClaudeCodeSession(db *gorm.DB, sessionID string) (*ClaudeCodeSession, error) {
	var row ClaudeCodeSession
	result := db.Where("session_id = ?", sessionID).Limit(1).Find(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("store: load claude code session %s: %w", sessionID, result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &row, nil
}

// SaveClaudeCodeSession upserts a session's record.
func SaveClaudeCodeSession(db *gorm.DB, sessionID, profile, settings, model string) error {
	err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "session_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"profile", "settings", "model", "updated_at"}),
	}).Create(&ClaudeCodeSession{SessionID: sessionID, Profile: profile, Settings: settings, Model: model}).Error
	if err != nil {
		return fmt.Errorf("store: save claude code session %s: %w", sessionID, err)
	}
	return nil
}
