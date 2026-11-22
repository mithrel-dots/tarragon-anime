package browser

import (
	"context"
	"errors"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
)

type frameBoundary struct {
	owner  *rod.Element
	parent *rod.Page // CDP session roots, set only when crossing sessions
	child  *rod.Page
}

type playerButton struct {
	*rod.Element
	video  *rod.Element
	frames []frameBoundary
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
	for _, frame := range b.frames {
		if err := frame.owner.ScrollIntoView(); err != nil {
			return err
		}
	}
	if err := b.ScrollIntoView(); err != nil {
		return err
	}
	ctx := root.GetContext()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var layout playerLayout
	verified := false
	for {
		next, err := b.layout()
		if err != nil {
			return err
		}
		err = b.hitTest(next)
		if err == nil && verified && next == layout {
			break
		}
		if err != nil && !errors.Is(err, &rod.CoveredError{}) && !errors.Is(err, cdp.ErrNodeNotFoundAtPos) {
			return err
		}
		layout, verified = next, err == nil
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	// Only the top-level tab performs input. An isolated renderer can still
	// report :hover when an ancestor covers it, so hit-test the live route again.
	if err := root.Mouse.MoveTo(layout.root); err != nil {
		return err
	}
	next, err := b.layout()
	if err != nil {
		return err
	}
	if next != layout {
		return ErrClickFailed
	}
	if err := b.hitTest(layout); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return root.Mouse.Click(proto.InputMouseButtonLeft, 1)
}

type playerLayout struct {
	inner, root proto.Point
	hits        [maxPlayFrames]frameHit
}

type frameHit struct {
	point, scroll proto.Point
}

func frameScroll(page *rod.Page) (proto.Point, error) {
	res, err := page.Eval(`() => ({x: window.scrollX, y: window.scrollY})`)
	if err != nil {
		return proto.Point{}, err
	}
	return proto.Point{X: res.Value.Get("x").Num(), Y: res.Value.Get("y").Num()}, nil
}

func (b *playerButton) layout() (playerLayout, error) {
	var layout playerLayout
	shape, err := b.Shape()
	if err != nil {
		return layout, err
	}
	point := shape.OnePointInside()
	if point == nil {
		return layout, ErrClickFailed
	}
	layout.inner = *point
	for i := len(b.frames) - 1; i >= 0; i-- {
		frame := b.frames[i]
		if frame.parent == nil {
			continue
		}
		model, err := (proto.DOMGetBoxModel{ObjectID: frame.owner.Object.ObjectID}).Call(frame.owner)
		if err != nil {
			return layout, err
		}
		if model.Model == nil {
			return layout, ErrClickFailed
		}
		content := model.Model.Content
		viewport, err := frame.child.Eval(`() => ({width: window.innerWidth, height: window.innerHeight})`)
		if err != nil {
			return layout, err
		}
		width, height := viewport.Value.Get("width").Num(), viewport.Value.Get("height").Num()
		// shortcut: only translate axis-aligned, unscaled iframe viewports; add transform mapping if needed.
		if len(content) != 8 || content[2]-content[0] != width || content[5]-content[1] != height ||
			content[1] != content[3] || content[2] != content[4] || content[5] != content[7] || content[6] != content[0] {
			return layout, ErrClickFailed
		}
		point.X += content[0]
		point.Y += content[1]
		scroll, err := frameScroll(frame.parent)
		if err != nil {
			return layout, err
		}
		layout.hits[i] = frameHit{point: *point, scroll: scroll}
	}
	layout.root = *point
	return layout, nil
}

func (b *playerButton) hitTest(layout playerLayout) error {
	enabled, err := b.Matches(`button:enabled:not([aria-disabled="true"])`)
	if err != nil {
		return err
	}
	paused, err := b.video.Eval(`() => this instanceof HTMLVideoElement && this.isConnected && this.paused`)
	if err != nil {
		return err
	}
	if !enabled || !paused.Value.Bool() {
		return ErrClickFailed
	}
	point, err := b.Interactable()
	if err != nil {
		return err
	}
	if *point != layout.inner {
		return ErrClickFailed
	}
	// Chromium hit-tests same-process ancestors within each session. Check the
	// iframe owner at every session boundary, finishing with the tab session.
	for i := len(b.frames) - 1; i >= 0; i-- {
		frame := b.frames[i]
		if frame.parent == nil {
			continue
		}
		node, err := frame.owner.Describe(1, false)
		if err != nil {
			return err
		}
		expected := layout.hits[i]
		scroll, err := frameScroll(frame.parent)
		if err != nil {
			return err
		}
		if scroll != expected.scroll {
			return cdp.ErrNodeNotFoundAtPos
		}
		hit, err := (proto.DOMGetNodeForLocation{
			X: int(expected.point.X + scroll.X),
			Y: int(expected.point.Y + scroll.Y),
		}).Call(frame.owner)
		if err != nil {
			return err
		}
		if hit.BackendNodeID != node.BackendNodeID {
			return ErrClickFailed
		}
	}
	return nil
}
