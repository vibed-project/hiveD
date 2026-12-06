package broker_test

import (
	"testing"

	"github.com/vibed-project/hiveD/internal/broker/brokertest"
	"github.com/vibed-project/hiveD/internal/store"
)

func TestEndToEnd(t *testing.T) {
	brokertest.RunEndToEnd(t, func(*testing.T) brokertest.Backing { return store.NewMemoryStore() })
}
