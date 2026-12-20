package model

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

// inputFilterInterval targets roughly one filtered sample per 60 Hz frame.
// This keeps continuous mouse input responsive while bounding how many
// terminal escape samples can queue ahead of later key presses.
const inputFilterInterval = 16 * time.Millisecond

// Filter coalesces high-frequency terminal mouse input before it reaches the
// Bubble Tea update loop. It is safe for use with tea.WithFilter.
type Filter struct {
	now               func() time.Time
	local, remote     mouseStream
	generation, epoch uint64
}

type mouseStream struct {
	lastMotion time.Time
	lastWheel  time.Time
	wheelDX    float64
	wheelDY    float64
}

// NewFilter returns a Bubble Tea input filter that coalesces high-frequency
// terminal mouse input before it reaches the update queue.
func NewFilter() *Filter {
	return &Filter{now: time.Now}
}

// Filter is passed to tea.WithFilter and runs before Bubble Tea dispatches a
// message to the model. Returning nil drops noisy samples at the input
// boundary, which is early enough to keep later key presses from waiting
// behind a mouse flood in the update queue.
func (f *Filter) Filter(model tea.Model, msg tea.Msg) tea.Msg {
	d, ok := msg.(remote.Delivery)
	if !ok {
		return f.coalesce(&f.local, msg)
	}
	m, ok := model.(*UI)
	if !ok || !m.acceptRemote(d) {
		return nil
	}
	// NOTE: History must not affect mouse streams.
	if d.Input.Kind == "history" {
		return remoteInputMsg{delivery: d}
	}
	if f.generation != d.Generation || f.epoch != d.Epoch {
		f.generation, f.epoch = d.Generation, d.Epoch
		f.remote = mouseStream{}
	}
	native := f.coalesce(&f.remote, m.remoteInput(d.Input))
	if native == nil {
		return nil
	}
	return remoteInputMsg{delivery: d, msg: native}
}

func (f *Filter) coalesce(stream *mouseStream, msg tea.Msg) tea.Msg {
	switch typed := msg.(type) {
	case tea.MouseWheelMsg:
		mouse := typed.Mouse()
		dx, dy := wheelDeltas(mouse)
		if oppositeSign(stream.wheelDX, dx) {
			stream.wheelDX = 0
		}
		if oppositeSign(stream.wheelDY, dy) {
			stream.wheelDY = 0
		}
		stream.wheelDX += dx
		stream.wheelDY += dy
		if !f.allow(&stream.lastWheel) {
			return nil
		}
		aggregated := common.CoalescedWheelMsg{
			Mouse:  mouse,
			DeltaX: stream.wheelDX,
			DeltaY: stream.wheelDY,
		}
		stream.wheelDX = 0
		stream.wheelDY = 0
		return aggregated

	case tea.MouseMotionMsg:
		if !f.allow(&stream.lastMotion) {
			return nil
		}
		return msg
	}

	return msg
}

// allow reports whether enough time has elapsed for the next sample in one
// coalescing stream. Each stream owns a separate last timestamp so wheel and
// motion events can be throttled independently.
func (f *Filter) allow(last *time.Time) bool {
	now := f.now
	if now == nil {
		now = time.Now
	}
	at := now()
	if !last.IsZero() && at.Sub(*last) < inputFilterInterval {
		return false
	}
	*last = at
	return true
}

// wheelDeltas converts Bubble Tea's wheel button direction into signed scroll
// deltas. Bubble Tea represents wheel movement as button presses, so we
// synthesize a unit delta for each sample and let Filter aggregate the units
// when events are coalesced.
func wheelDeltas(mouse tea.Mouse) (float64, float64) {
	switch mouse.Button {
	case tea.MouseWheelUp:
		return 0, -1
	case tea.MouseWheelDown:
		return 0, 1
	case tea.MouseWheelLeft:
		return -1, 0
	case tea.MouseWheelRight:
		return 1, 0
	default:
		return 0, 0
	}
}

func oppositeSign(a, b float64) bool {
	return (a < 0 && b > 0) || (a > 0 && b < 0)
}
