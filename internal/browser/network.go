package browser

import (
	"errors"
	"fmt"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
)

var attachFrames = proto.TargetSetAutoAttach{
	AutoAttach: true, Flatten: true, WaitForDebuggerOnStart: true,
	Filter: proto.TargetTargetFilter{{Type: "iframe"}, {Exclude: true}},
}

// Subscribe before navigating. Pause each isolated frame until its Network
// domain and recursive auto-attach are enabled, so early requests aren't lost.
func observeNetwork(root *rod.Page, events <-chan *rod.Message, col *collector, errs chan<- error) {
	sessions := map[proto.TargetSessionID]bool{root.SessionID: true}
	for msg := range events {
		var detached proto.TargetDetachedFromTarget
		if msg.Load(&detached) {
			delete(sessions, detached.SessionID)
		}
		if !sessions[msg.SessionID] {
			continue
		}
		switch msg.Method {
		case "Target.attachedToTarget":
			var ev proto.TargetAttachedToTarget
			msg.Load(&ev)
			sessions[ev.SessionID] = true
			// PageFromSession suffices for CDP commands, without a second
			// attachment or a full Rod page.
			child := root.Browser().Context(root.GetContext()).PageFromSession(ev.SessionID)
			err := (proto.NetworkEnable{}).Call(child)
			if err == nil {
				err = attachFrames.Call(child)
			}
			if ev.WaitingForDebugger {
				resumeErr := (proto.RuntimeRunIfWaitingForDebugger{}).Call(child)
				if err == nil {
					err = resumeErr
				}
			}
			// Navigation can remove the frame before its session is ready.
			if errors.Is(err, cdp.ErrSessionNotFound) {
				delete(sessions, ev.SessionID)
				continue
			}
			if err != nil {
				errs <- fmt.Errorf("observe isolated frame network: %w", err)
				return
			}
		case "Network.requestWillBeSent":
			var ev proto.NetworkRequestWillBeSent
			msg.Load(&ev)
			ev.RequestID = sessionRequest(msg.SessionID, ev.RequestID)
			col.request(&ev)
		case "Network.responseReceived":
			var ev proto.NetworkResponseReceived
			msg.Load(&ev)
			ev.RequestID = sessionRequest(msg.SessionID, ev.RequestID)
			col.response(&ev)
		case "Network.requestWillBeSentExtraInfo":
			var ev proto.NetworkRequestWillBeSentExtraInfo
			msg.Load(&ev)
			ev.RequestID = sessionRequest(msg.SessionID, ev.RequestID)
			col.extraInfo(&ev)
		case "Network.loadingFailed":
			var ev proto.NetworkLoadingFailed
			msg.Load(&ev)
			ev.RequestID = sessionRequest(msg.SessionID, ev.RequestID)
			col.failed(&ev)
		case "Network.dataReceived":
			var ev proto.NetworkDataReceived
			msg.Load(&ev)
			ev.RequestID = sessionRequest(msg.SessionID, ev.RequestID)
			col.data(&ev)
		case "Page.loadEventFired":
			if msg.SessionID == root.SessionID {
				col.loaded()
			}
		}
	}
}

// CDP request IDs are only meaningful within a session.
func sessionRequest(session proto.TargetSessionID, id proto.NetworkRequestID) proto.NetworkRequestID {
	return proto.NetworkRequestID(string(session) + "/" + string(id))
}
