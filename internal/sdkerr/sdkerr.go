// Package sdkerr holds sentinel errors shared between the public gosdk
// package and internal layers. It exists to break an import cycle: the
// public sentinel (gosdk.ErrAlreadyClosed) must be MATCHABLE via
// errors.Is on errors that originate deep inside internal packages
// (api.ErrClosed on post-Close catalog calls), but internal packages
// cannot import the gosdk root. Both sides reference this leaf instead.
package sdkerr

import (
	"errors"
	"fmt"
)

// ErrClosed is the closed-client sentinel. gosdk.ErrAlreadyClosed IS
// this value; internal layers wrap it so every post-Close error path
// classifies under the single public sentinel.
var ErrClosed = errors.New("gosdk: client closed")

// BrokerError is a message broker's refusal or close, reduced to the parts
// that are safe to hand to callers: the AMQP reply code and a copy of the
// reply text from which the access token has been removed. The library error
// the broker's reply arrived in is deliberately not kept: its exported fields
// would carry the unredacted text.
type BrokerError struct {
	// Code is the AMQP reply code (for example 403 for a refused access).
	Code int
	// Reason is the broker's reply text with every form of the access token
	// replaced by a placeholder. Empty when the text could not be made safe.
	Reason string
	// Server is true when the broker, not the client, initiated the close.
	Server bool
	// Recover is true when the broker says the operation may succeed if retried.
	Recover bool

	// text replaces the usual text when that would hold a piece of the access
	// token: a token short enough to appear in the fixed prefix or the code.
	text string
}

// WithText sets the whole text of e's Error, for one whose usual text would hold
// a piece of the access token.
func WithText(e *BrokerError, text string) {
	e.text = text
}

func (e *BrokerError) Error() string {
	if e.text != "" {
		return e.text
	}
	if e.Reason == "" {
		return fmt.Sprintf("gosdk: broker error (code %d)", e.Code)
	}
	return fmt.Sprintf("gosdk: broker error (code %d): %s", e.Code, e.Reason)
}
