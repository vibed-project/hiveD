package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/store"
)

// LogSource is the part of an Executor that RunService.Logs reads from.
type LogSource interface {
	List(ctx context.Context) ([]executor.CellInfo, error)
	Logs(ctx context.Context, h executor.CellHandle, opts executor.LogOptions) (io.ReadCloser, error)
}

const (
	// logChunkBytes bounds the data in one RunLogChunk.
	logChunkBytes = 32 << 10
	// defaultLogPoll is how often a follower checks for the next attempt.
	defaultLogPoll = time.Second
)

// WithRunLogs lets a RunHandler serve Logs from an Executor's Cells.
func (h *RunHandler) WithRunLogs(src LogSource) *RunHandler {
	h.cells = src
	return h
}

// Logs streams the output of a Run's Cells, oldest attempt first. Each Cell
// starts with a chunk that has no data and names its attempt. With follow, it
// waits for the next attempt's Cell after one ends, until the Run is
// terminal and every Cell has been read.
//
// The Scheduler keeps the stopped Cells of earlier attempts until the Run is
// terminal, so they can be read here. A Cell removed in the meantime (its
// Run ended and the retention passed) is skipped.
func (h *RunHandler) Logs(ctx context.Context, req *connect.Request[v1alpha1.RunLogsRequest], stream *connect.ServerStream[v1alpha1.RunLogChunk]) error {
	if h.cells == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("api: this Keeper runs no executor, so there are no Cell logs"))
	}
	if req.Msg.GetSince() != nil {
		return invalidArgument("api: since is not supported yet")
	}
	colony, err := scopeColony(ctx, req.Msg.GetColony())
	if err != nil {
		return err
	}
	name := req.Msg.GetName()
	if err := validateName("name", name); err != nil {
		return err
	}
	r, err := runs.Get(ctx, h.store, colony, name)
	if err != nil {
		return mapStoreErr(err)
	}
	uid := r.Resource.UID
	follow := req.Msg.GetFollow()
	poll := h.logPoll
	if poll <= 0 {
		poll = defaultLogPoll
	}

	next := int32(1) // the lowest attempt not sent yet
	for {
		cells, err := h.runCells(ctx, colony, name, uid, next)
		if err != nil {
			return err
		}
		for _, c := range cells {
			if err := sendCellLogs(ctx, h.cells, stream, c, follow && c.Status.State != executor.StateExited); err != nil {
				return err
			}
			next = c.ID.Attempt + 1
		}
		if !follow {
			return nil
		}

		r, err := runs.Get(ctx, h.store, colony, name)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil // deleted: nothing more will come
		case err != nil:
			return mapStoreErr(err)
		case r.Resource.UID != uid:
			return nil // replaced by another Run of that name
		case runs.Terminal(r.Status.Phase):
			// The last Cell may have been created after the list above.
			last, err := h.runCells(ctx, colony, name, uid, next)
			if err != nil {
				return err
			}
			if len(last) == 0 {
				return nil
			}
			continue
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// runCells returns the Run's Cells from attempt `from` on, in attempt order.
func (h *RunHandler) runCells(ctx context.Context, colony, name, uid string, from int32) ([]executor.CellInfo, error) {
	all, err := h.cells.List(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("api: list cells: %w", err))
	}
	out := slices.DeleteFunc(all, func(c executor.CellInfo) bool {
		return c.ID.Colony != colony || c.ID.Run != name || c.ID.RunUID != uid || c.ID.Attempt < from
	})
	slices.SortFunc(out, func(a, b executor.CellInfo) int { return int(a.ID.Attempt - b.ID.Attempt) })
	return out, nil
}

// sendCellLogs streams one Cell. A Cell that is gone, or goes while it is
// read, ends its part quietly: that is how the Scheduler removes Cells.
func sendCellLogs(ctx context.Context, src LogSource, stream *connect.ServerStream[v1alpha1.RunLogChunk], c executor.CellInfo, follow bool) error {
	chunk := func(data []byte) *v1alpha1.RunLogChunk {
		return &v1alpha1.RunLogChunk{
			Ts: timestamppb.Now(), Data: data, CellRef: c.Handle.Ref, Attempt: c.ID.Attempt,
		}
	}
	if err := stream.Send(chunk(nil)); err != nil {
		return err
	}
	rc, err := src.Logs(ctx, c.Handle, executor.LogOptions{Follow: follow})
	switch {
	case errors.Is(err, executor.ErrNotFound):
		return nil
	case err != nil && ctx.Err() != nil:
		return nil
	case err != nil:
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("api: logs of cell %s: %w", c.Handle.Ref, err))
	}
	defer func() { _ = rc.Close() }()

	buf := make([]byte, logChunkBytes)
	for {
		n, err := rc.Read(buf)
		if n > 0 {
			if serr := stream.Send(chunk(slices.Clone(buf[:n]))); serr != nil {
				return serr
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), ctx.Err() != nil:
			return nil
		default:
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("api: read logs of cell %s: %w", c.Handle.Ref, err))
		}
	}
}
