package fake

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/executortest"
)

func TestContract(t *testing.T) {
	f := New()
	var n atomic.Int32
	executortest.Run(t, executortest.Harness{
		Executor: f,
		NewID: func() executor.CellID {
			i := n.Add(1)
			return executor.CellID{Colony: "acme", Run: fmt.Sprintf("run-%d", i), RunUID: fmt.Sprintf("uid-%d", i), Attempt: 1}
		},
		Spec: func(id executor.CellID, _ executortest.Behaviour) executor.CellSpec {
			return executor.CellSpec{ID: id, Image: "test-image"}
		},
		Started: func(t *testing.T, h executor.CellHandle, b executortest.Behaviour) {
			if err := f.WriteLog(h, b.Print+"\n"); err != nil {
				t.Fatal(err)
			}
			if b.Exit != nil {
				if err := f.Exit(h, *b.Exit); err != nil {
					t.Fatal(err)
				}
			}
		},
	})
}

func TestFailNextProvision(t *testing.T) {
	f := New()
	boom := errors.New("boom")
	spec := executor.CellSpec{ID: executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}, Image: "i"}
	f.FailNextProvision(boom)
	if _, err := f.Provision(context.Background(), spec); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if cells, _ := f.List(context.Background()); len(cells) != 0 {
		t.Fatalf("a failed Provision left %d cells", len(cells))
	}
	if _, err := f.Provision(context.Background(), spec); err != nil {
		t.Fatalf("retry: %v", err)
	}
}
