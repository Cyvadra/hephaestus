package store

import "gorm.io/gorm"

// SessionAutoApprove reports whether permission requests in sessionID are
// automatically approved. A missing session reports false.
func SessionAutoApprove(db *gorm.DB, sessionID uint) (bool, error) {
	var enabled []bool
	if err := db.Model(&Session{}).Where("id = ?", sessionID).Limit(1).Pluck("auto_approve", &enabled).Error; err != nil {
		return false, err
	}
	return len(enabled) == 1 && enabled[0], nil
}

// SetSessionAutoApprove persists the session's automatic-approval policy.
func SetSessionAutoApprove(db *gorm.DB, sessionID uint, enabled bool) error {
	return db.Model(&Session{}).Where("id = ?", sessionID).Update("auto_approve", enabled).Error
}
