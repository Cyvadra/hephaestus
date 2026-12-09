package interaction

// Controls routes runtime interaction operations to the process owning a session.
// LocalControls supplies the default that services start with.
type Controls struct {
	Pending func(uint) (Request, bool, error)
	// RespondPermission answers requestID, or the current prompt when it is zero.
	RespondPermission func(uint, uint64, bool) error
	RespondQuestions  func(uint, uint64, []Answer) error
	EnableAutoApprove func(uint) error
	SetAutoApprove    func(uint, bool) error
}

func LocalControls(m *Manager) Controls {
	return Controls{
		Pending:          func(id uint) (Request, bool, error) { r, ok := m.Pending(id); return r, ok, nil },
		RespondQuestions: m.RespondQuestions, RespondPermission: m.RespondPermission,
		EnableAutoApprove: m.EnableAutoApprove,
		SetAutoApprove:    func(id uint, enabled bool) error { m.SetAutoApprove(id, enabled); return nil },
	}
}

// Pending returns a detached snapshot, never the manager's mutable slices.
func (m *Manager) Pending(sessionID uint) (Request, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending[sessionID]
	if p == nil {
		return Request{}, false
	}
	r := p.request
	r.Questions = append([]Question(nil), r.Questions...)
	for i := range r.Questions {
		r.Questions[i].Options = append([]Option(nil), r.Questions[i].Options...)
	}
	return r, true
}
