package storeutil

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// A keyset cursor carries the last position, so changing a task's RunAt
// cannot invalidate the position itself. Page size is independent of filters.
type Cursor struct {
	Namespace string
	Type      string
	Statuses  []scheduler.Status
	From, To  time.Time
	At        time.Time
	ID        string
}

func (c Cursor) Encode() (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", scheduler.ErrInvalidList
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func Position(space string, o scheduler.ListOptions) (Cursor, error) {
	slices.Sort(o.Statuses)
	c := Cursor{Namespace: space, Type: o.Type, Statuses: slices.Compact(o.Statuses),
		From: o.RunFrom.UTC(), To: o.RunTo.UTC()}
	if len(c.Statuses) == 0 {
		c.Statuses = nil
	}
	if o.Cursor == "" {
		return c, nil
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(o.Cursor)
	var p Cursor
	if err != nil || json.Unmarshal(data, &p) != nil || p.At.IsZero() || !ValidName(p.ID) {
		return Cursor{}, scheduler.ErrInvalidList
	}
	c.At, c.ID = p.At.UTC(), p.ID
	// Re-encoding with the current scope also rejects noncanonical input.
	if encoded, err := c.Encode(); err != nil || encoded != o.Cursor {
		return Cursor{}, scheduler.ErrInvalidList
	}
	return c, nil
}
