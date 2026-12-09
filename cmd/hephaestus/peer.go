package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/Cyvadra/hephaestus/internal/chatrun"
	"github.com/Cyvadra/hephaestus/internal/instance"
	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/internal/server"
	"github.com/Cyvadra/hephaestus/internal/steering"
	"github.com/Cyvadra/hephaestus/internal/store"
)

const peerCallTimeout = 10 * time.Second

// peerFinder locates live peers; *instance.Instance implements it.
type peerFinder interface {
	RemotePeer(owner string) (instance.Peer, bool, error)
	LeaderPeer() (instance.Peer, bool, error)
}

// peerRouter runs session-scoped chat-run controls where the run executes.
// HTTP requests are forwarded by the server, but external channels call the
// leader's command service directly, while the run may belong to an older
// process still draining after a deploy; its cancel handle and steering
// queue exist only in that process's memory.
type peerRouter struct {
	peers  peerFinder
	runs   *chatrun.Service
	client *http.Client
}

func newPeerRouter(peers peerFinder, runs *chatrun.Service) *peerRouter {
	return &peerRouter{peers: peers, runs: runs, client: &http.Client{Timeout: peerCallTimeout}}
}

// owner returns the peer executing sessionID's active run, or false when
// it runs here, has no live owner, or the session is idle; those cases are
// handled locally, which also yields the usual not-found error.
func (p *peerRouter) owner(sessionID uint) (instance.Peer, bool, error) {
	run, err := p.runs.ActiveForSession(sessionID)
	if errors.Is(err, chatrun.ErrRunNotFound) {
		return instance.Peer{}, false, nil
	}
	if err != nil {
		return instance.Peer{}, false, err
	}
	return p.peers.RemotePeer(run.OwnerInstance)
}

// CancelSession cancels sessionID's active run wherever it executes.
func (p *peerRouter) CancelSession(sessionID uint) error {
	peer, remote, err := p.owner(sessionID)
	if err != nil {
		return err
	}
	if !remote {
		return p.runs.CancelSession(sessionID)
	}
	return p.call(peer, http.MethodPost, sessionPath(sessionID, "chat-run/cancel"), nil, nil)
}

// PutSteering queues steering for sessionID's active run wherever it
// executes.
func (p *peerRouter) PutSteering(sessionID uint, text string, mode steering.Mode) (steering.Outcome, uint, error) {
	peer, remote, err := p.owner(sessionID)
	if err != nil {
		return "", 0, err
	}
	if !remote {
		return p.runs.PutSteering(sessionID, text, mode)
	}
	var resp server.PeerSteeringResponse
	if err := p.call(peer, http.MethodPut, sessionPath(sessionID, "chat-run/steering"), server.PeerSteeringRequest{Text: text, Mode: mode}, &resp); err != nil {
		return "", 0, err
	}
	return resp.Outcome, resp.RunID, nil
}

// CancelSteering withdraws sessionID's pending steering wherever its run
// executes.
func (p *peerRouter) CancelSteering(sessionID uint) (bool, error) {
	peer, remote, err := p.owner(sessionID)
	if err != nil {
		return false, err
	}
	if !remote {
		return p.runs.CancelSteering(sessionID)
	}
	var resp server.PeerCancelSteeringResponse
	if err := p.call(peer, http.MethodDelete, sessionPath(sessionID, "chat-run/steering"), nil, &resp); err != nil {
		return false, err
	}
	return resp.Cancelled, nil
}

// HandSteeringFallbackToLeader asks the leader to start the follow-up turn
// for steering this draining process's finished run left unclaimed. It
// returns false when no other process leads, so the caller starts it here.
func (p *peerRouter) HandSteeringFallbackToLeader(sourceRunID, sessionID uint) (bool, error) {
	leader, ok, err := p.peers.LeaderPeer()
	if err != nil || !ok {
		return false, err
	}
	if err := p.call(leader, http.MethodPost, sessionPath(sessionID, "steering-fallback-receipt"), server.PeerSteeringReceiptRequest{SourceRunID: sourceRunID}, nil); err != nil {
		return false, err
	}
	return true, nil
}

func sessionPath(sessionID uint, suffix string) string {
	return fmt.Sprintf("/internal/peer/sessions/%d/%s", sessionID, suffix)
}

// errOutcomeUnknown marks a peer call that failed after the request may
// have been delivered, e.g. a timeout waiting for the response.
var errOutcomeUnknown = errors.New("peer call outcome unknown")

func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// peerCallError carries a peer's failure message while matching the
// chatrun sentinel it corresponds to under errors.Is.
type peerCallError struct {
	sentinel error
	message  string
}

func (e *peerCallError) Error() string { return e.message }
func (e *peerCallError) Unwrap() error { return e.sentinel }

func (p *peerRouter) call(peer instance.Peer, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, "http://"+peer.Addr+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set(server.PeerTokenHeader, peer.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if !isDialError(err) {
			// The request may have reached the peer and taken effect.
			err = fmt.Errorf("%w: %w", errOutcomeUnknown, err)
		}
		return fmt.Errorf("peer %s: %w", peer.ID, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("peer %s: read response: %w", peer.ID, err)
	}
	if resp.StatusCode >= 300 {
		var failure server.PeerError
		if json.Unmarshal(payload, &failure) != nil || failure.Error == "" {
			return fmt.Errorf("peer %s: %s %s: status %d", peer.ID, method, path, resp.StatusCode)
		}
		switch failure.Code {
		case server.PeerErrNotFound:
			return &peerCallError{sentinel: chatrun.ErrRunNotFound, message: failure.Error}
		case server.PeerErrInteractionNoPending:
			return &peerCallError{sentinel: interaction.ErrNoPending, message: failure.Error}
		case server.PeerErrInteractionInvalidResponse:
			return &peerCallError{sentinel: interaction.ErrInvalidResponse, message: failure.Error}
		case server.PeerErrInteractionRequestMismatch:
			return &peerCallError{sentinel: interaction.ErrRequestMismatch, message: failure.Error}
		case server.PeerErrFinished:
			return &peerCallError{sentinel: chatrun.ErrRunFinished, message: failure.Error}
		default:
			return errors.New(failure.Error)
		}
	}
	if out == nil || len(payload) == 0 {
		return nil
	}
	return json.Unmarshal(payload, out)
}

// handSteeringToLeader moves steering a draining process's finished run
// left unclaimed to the leader. Any delivery error retains the durable keyed
// receipt for retry; local acceptance is used only when no remote leader exists.
func handSteeringToLeader(peers *peerRouter, runs *chatrun.Service, chatRunID, sessionID uint, startHere func(uint, uint) error) {
	receipt, ok, err := runs.PrepareSteeringFallback(chatRunID)
	if err != nil {
		log.Printf("steering: persist fallback run %d: %v", chatRunID, err)
		return
	}
	if !ok {
		return
	}
	if err := deliverSteeringReceipt(peers, *receipt, startHere); err != nil {
		log.Printf("steering: fallback run %d retained for retry: %v", chatRunID, err)
		return
	}
	// Reading the committed acceptance acknowledges the originating claim.
	if _, _, err := runs.PrepareSteeringFallback(chatRunID); err != nil {
		log.Printf("steering: confirm fallback run %d: %v", chatRunID, err)
	}
}

func deliverSteeringReceipt(peers *peerRouter, receipt store.SteeringReceipt, startHere func(uint, uint) error) error {
	handed, err := peers.HandSteeringFallbackToLeader(receipt.SourceRunID, receipt.SessionID)
	if err != nil {
		return err
	}
	if handed {
		return nil
	}
	return startHere(receipt.SourceRunID, receipt.SessionID)
}
