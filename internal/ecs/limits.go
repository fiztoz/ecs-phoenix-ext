package ecs

import (
	"context"
	"fmt"
	"io"
	"sync"
)

const (
	// Keep the complete poll comfortably below the reference pod's 128 MiB
	// limit after JSON/XML decoding and the poller's derived copies.
	maxECSPageBodyBytes      int64 = 2 << 20
	maxECSPollBodyBytes      int64 = 8 << 20
	maxECSBucketsPerList           = 10_000
	maxECSPollRows                 = 2*maxECSBucketsPerList + 1
	maxPaginationMarkerBytes       = 1024
)

type pollBudgetContextKey struct{}

type pollBudget struct {
	mu              sync.Mutex
	bodyBytesLeft   int64
	decodedRowsLeft int
}

func newPollBudget() *pollBudget {
	return &pollBudget{
		bodyBytesLeft:   maxECSPollBodyBytes,
		decodedRowsLeft: maxECSPollRows,
	}
}

// WithPollBudget returns a child context carrying fresh aggregate limits for
// one billing and inventory poll. Client entry points add a private budget
// when called independently, so they retain the same fail-closed behavior.
func WithPollBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, pollBudgetContextKey{}, newPollBudget())
}

func ensurePollBudget(ctx context.Context) context.Context {
	if pollBudgetFromContext(ctx) != nil {
		return ctx
	}
	return WithPollBudget(ctx)
}

func pollBudgetFromContext(ctx context.Context) *pollBudget {
	b, _ := ctx.Value(pollBudgetContextKey{}).(*pollBudget)
	return b
}

func (b *pollBudget) consumeBodyBytes(n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.bodyBytesLeft {
		return fmt.Errorf("poll response bytes exceed %d-byte limit", maxECSPollBodyBytes)
	}
	b.bodyBytesLeft -= n
	return nil
}

func (b *pollBudget) consumeRows(n int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.decodedRowsLeft {
		return fmt.Errorf("poll decoded rows exceed %d-row limit", maxECSPollRows)
	}
	b.decodedRowsLeft -= n
	return nil
}

func readPollResponseBody(ctx context.Context, r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxECSPageBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxECSPageBodyBytes {
		return nil, fmt.Errorf("response exceeds %d-byte page limit", maxECSPageBodyBytes)
	}
	b := pollBudgetFromContext(ctx)
	if b == nil {
		return nil, fmt.Errorf("poll budget is not initialized")
	}
	if err := b.consumeBodyBytes(int64(len(body))); err != nil {
		return nil, err
	}
	return body, nil
}

func consumePollRows(ctx context.Context, n int) error {
	b := pollBudgetFromContext(ctx)
	if b == nil {
		return fmt.Errorf("poll budget is not initialized")
	}
	return b.consumeRows(n)
}

func validatePaginationMarker(marker string) error {
	if len(marker) > maxPaginationMarkerBytes {
		return fmt.Errorf("pagination marker exceeds %d-byte limit", maxPaginationMarkerBytes)
	}
	return nil
}
