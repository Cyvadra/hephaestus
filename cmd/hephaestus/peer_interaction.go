package main

import (
	"net/http"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/server"
)

// InteractionControls routes once to the active owner. Failed remote operations
// are never replayed locally: the owner may already have accepted the response.
func (p *peerRouter) InteractionControls(manager *interaction.Manager) interaction.Controls {
	local := interaction.LocalControls(manager)
	send := func(id uint, req server.PeerInteractionRequest, fallback func() error) error {
		peer, remote, err := p.owner(id)
		if err != nil {
			return err
		}
		if !remote {
			return fallback()
		}
		return p.call(peer, http.MethodPost, sessionPath(id, "interaction"), req, nil)
	}
	return interaction.Controls{
		Pending: func(id uint) (interaction.Request, bool, error) {
			peer, remote, err := p.owner(id)
			if err != nil {
				return interaction.Request{}, false, err
			}
			if !remote {
				return local.Pending(id)
			}
			var out server.PeerPendingInteraction
			err = p.call(peer, http.MethodGet, sessionPath(id, "interaction"), nil, &out)
			return out.Request, out.Pending, err
		},
		RespondPermission: func(id uint, requestID uint64, approved bool) error {
			return send(id, server.PeerInteractionRequest{Operation: "respond", RequestID: requestID, Approved: approved}, func() error { return local.RespondPermission(id, requestID, approved) })
		},
		RespondQuestions: func(id uint, requestID uint64, answers []interaction.Answer) error {
			return send(id, server.PeerInteractionRequest{Operation: "questions", RequestID: requestID, Answers: answers}, func() error { return local.RespondQuestions(id, requestID, answers) })
		},
		EnableAutoApprove: func(id uint) error {
			return send(id, server.PeerInteractionRequest{Operation: "enable"}, func() error { return local.EnableAutoApprove(id) })
		},
		SetAutoApprove: func(id uint, enabled bool) error {
			return send(id, server.PeerInteractionRequest{Operation: "set", Enabled: enabled}, func() error { return local.SetAutoApprove(id, enabled) })
		},
	}
}
