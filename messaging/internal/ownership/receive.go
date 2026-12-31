package ownership

import "context"

// Token prevents external consumers from accidentally satisfying the
// private protocol. Public Receive always returns fully independent data.
type Token struct{}

const WorkerCopySize = 32 << 10

// ReceiveInto may reuse the runtime's empty scratch slice. When deferred
// is true the runtime must finish each large read exactly once, including
// on validation failure or cancellation. Public Receive never borrows.
type Receiver[M any] interface {
	ReceiveInto(ctx context.Context, limit int, dst []M, deferred bool, token Token) ([]M, error)
	FinishRead(M, bool, Token) M
}
