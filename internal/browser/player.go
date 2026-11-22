package browser

import (
	"context"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

type frameBoundary struct {
	owner  *rod.Element
	parent *rod.Page // the root of the CDP session that owns the iframe element
}

type playerButton struct {
	*rod.Element
	boundaries []frameBoundary
}

func isolatedFramePage(frame *rod.Page) (*rod.Page, error) {
	b := frame.Browser().Context(frame.GetContext())
	targets, err := (proto.TargetGetTargets{
		Filter: proto.TargetTargetFilter{{Type: "iframe"}, {Exclude: true}},
	}).Call(b)
	if err != nil {
		return nil, err
	}
	for _, info := range targets.TargetInfos {
		if info.TargetID != proto.TargetTargetID(frame.FrameID) {
			continue
		}
		// Rod's Element.Frame only switches frame IDs within the same session.
		page, err := b.PageFromTarget(info.TargetID)
		if err == nil && page.GetContext().Err() != nil {
			b.RemoveState(info.TargetID)
			page, err = b.PageFromTarget(info.TargetID)
		}
		if err == nil {
			context.AfterFunc(frame.GetContext(), func() { b.RemoveState(info.TargetID) })
		}
		return page, err
	}
	return frame, nil
}

func (b *playerButton) click(root *rod.Page) error {
	if len(b.boundaries) == 0 {
		return b.Click(proto.InputMouseButtonLeft, 1)
	}
	point, err := b.WaitInteractable()
	if err != nil {
		return err
	}
	for i := len(b.boundaries) - 1; i >= 0; i-- {
		boundary := b.boundaries[i]
		node, err := boundary.owner.Describe(1, false)
		if err != nil {
			return err
		}
		model, err := (proto.DOMGetBoxModel{BackendNodeID: node.BackendNodeID}).Call(boundary.owner)
		if err != nil {
			return err
		}
		content := model.Model.Content
		if len(content) != 8 {
			return ErrClickFailed
		}
		// shortcut: translate ordinary iframe viewports, add transform mapping if needed.
		point.X += content[0]
		point.Y += content[1]
		scroll, err := boundary.parent.Eval(`() => ({x: window.scrollX, y: window.scrollY})`)
		if err != nil {
			return err
		}
		hit, err := (proto.DOMGetNodeForLocation{
			X: int(point.X) + scroll.Value.Get("x").Int(),
			Y: int(point.Y) + scroll.Value.Get("y").Int(),
		}).Call(boundary.owner)
		if err != nil {
			return err
		}
		if hit.BackendNodeID != node.BackendNodeID {
			return ErrClickFailed
		}
	}
	// Dispatch through the tab so Chromium hit-tests the visible page. Sending
	// input directly to an OOPIF can bypass a covering element in its parent.
	if err := root.Mouse.MoveTo(*point); err != nil {
		return err
	}
	hovered, err := b.Matches(`button:enabled:hover:not([aria-disabled="true"])`)
	if err != nil {
		return err
	}
	if !hovered {
		return ErrClickFailed
	}
	return root.Mouse.Click(proto.InputMouseButtonLeft, 1)
}
