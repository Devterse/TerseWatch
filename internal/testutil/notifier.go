package testutil

import (
	"context"
	"slices"
	"sync"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// Edit is one recorded EditableNotifier.Edit call.
type Edit struct {
	Ref domain.MessageRef
	Msg domain.AlertMessage
}

// Notifier is a recording domain.Notifier. Each successful send gets a
// MessageRef{Channel: name, ChatID: -1, MessageID: 1, 2, ...}; a failing send
// (SetSendErr) is not recorded. Safe for concurrent use.
type Notifier struct {
	name string

	mu      sync.Mutex
	nextID  int64
	sends   []domain.AlertMessage
	edits   []Edit
	sendErr error
	editErr error
}

var _ domain.Notifier = (*Notifier)(nil)

// NewNotifier returns a recording Notifier that cannot edit messages.
func NewNotifier(name string) *Notifier { return &Notifier{name: name} }

// Name implements domain.Notifier.
func (n *Notifier) Name() string { return n.name }

// Send implements domain.Notifier.
func (n *Notifier) Send(_ context.Context, msg domain.AlertMessage) error {
	_, err := n.send(msg)
	return err
}

func (n *Notifier) send(msg domain.AlertMessage) ([]domain.MessageRef, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.sendErr != nil {
		return nil, n.sendErr
	}
	n.sends = append(n.sends, msg)
	n.nextID++
	return []domain.MessageRef{{Channel: n.name, ChatID: -1, MessageID: n.nextID}}, nil
}

// SetSendErr makes every following send fail with err (nil: succeed).
func (n *Notifier) SetSendErr(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sendErr = err
}

// Sends returns the successfully sent messages, in order.
func (n *Notifier) Sends() []domain.AlertMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.sends)
}

// EditableNotifier is a recording domain.EditableNotifier.
type EditableNotifier struct{ Notifier }

var _ domain.EditableNotifier = (*EditableNotifier)(nil)

// NewEditableNotifier returns a recording EditableNotifier.
func NewEditableNotifier(name string) *EditableNotifier {
	return &EditableNotifier{Notifier{name: name}}
}

// SendTracked implements domain.EditableNotifier.
func (n *EditableNotifier) SendTracked(_ context.Context, msg domain.AlertMessage) ([]domain.MessageRef, error) {
	return n.send(msg)
}

// Edit implements domain.EditableNotifier; it is recorded even when it
// fails (SetEditErr).
func (n *EditableNotifier) Edit(_ context.Context, ref domain.MessageRef, msg domain.AlertMessage) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.edits = append(n.edits, Edit{Ref: ref, Msg: msg})
	return n.editErr
}

// SetEditErr makes every following Edit fail with err (nil: succeed).
func (n *EditableNotifier) SetEditErr(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.editErr = err
}

// Edits returns the recorded edits, in order.
func (n *EditableNotifier) Edits() []Edit {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.edits)
}
