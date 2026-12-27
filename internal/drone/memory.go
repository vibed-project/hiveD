package drone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	episodicv1 "github.com/vibed-project/hiveD/gen/mindd/episodic/v1"
	kvv1 "github.com/vibed-project/hiveD/gen/mindd/kv/v1"
	"github.com/vibed-project/hiveD/internal/memory"
)

// ErrReplaced means another Cell has written the Run's checkpoint since this
// one read it, so this Cell has been replaced and must stop.
var ErrReplaced = errors.New("drone: the Run's checkpoint was changed by another Cell")

// Event is one entry for the Run's episodic memory.
type Event struct {
	// DedupKey makes the append idempotent. It is built from the step and the
	// entry's place in it, never from the attempt, so a replacement Cell that
	// repeats a step writes nothing new.
	DedupKey string
	Role     string
	Payload  []byte
}

// Memory is the Run's memory: a checkpoint and a log of what was said.
type Memory interface {
	// Load returns the saved checkpoint, or nil if there is none.
	Load(ctx context.Context) (*Checkpoint, error)
	// Save replaces the checkpoint. It returns ErrReplaced if another Cell
	// saved one since Load or the last Save.
	Save(ctx context.Context, c Checkpoint) (ref string, err error)
	// Append adds an event unless one with the same DedupKey exists. It fails
	// if the existing one says something else.
	Append(ctx context.Context, e Event) error
}

// NoMemory is the memory of a Run whose manifest has none, because the Keeper
// has no mindD configured. Nothing is kept: there is no checkpoint to load, a
// save keeps nothing and the transcript is not logged. A Cell that is lost
// starts its Run again from the beginning.
type NoMemory struct{}

// Load returns no checkpoint.
func (NoMemory) Load(context.Context) (*Checkpoint, error) { return nil, nil }

// Save keeps nothing and returns no reference.
func (NoMemory) Save(context.Context, Checkpoint) (string, error) { return "", nil }

// Append keeps nothing.
func (NoMemory) Append(context.Context, Event) error { return nil }

// MindMemory keeps a Run's memory in mindD (ADR-0004): the checkpoint under
// one kv key, and the transcript as episodic events of the Run's session.
type MindMemory struct {
	client *memory.Client
	cfg    *v1alpha1.MemoryConfig

	// version is the version of the checkpoint this Cell last read or wrote.
	version *uint64
}

// NewMindMemory returns a MindMemory for the memory a manifest describes.
func NewMindMemory(c *memory.Client, cfg *v1alpha1.MemoryConfig) (*MindMemory, error) {
	if cfg.GetKeyPrefix() == "" {
		return nil, errors.New("drone: the manifest gives no memory key prefix")
	}
	return &MindMemory{client: c, cfg: cfg}, nil
}

func (m *MindMemory) key() string { return m.cfg.GetKeyPrefix() + "checkpoint" }

// Load implements Memory.
func (m *MindMemory) Load(ctx context.Context) (*Checkpoint, error) {
	res, err := m.client.KV.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Namespace: m.cfg.GetKvNamespace(), Key: m.key()}))
	if err != nil {
		return nil, fmt.Errorf("drone: read checkpoint: %w", err)
	}
	if !res.Msg.GetFound() {
		m.version = nil
		return nil, nil
	}
	v := res.Msg.GetVersion()
	m.version = &v
	var c Checkpoint
	if err := json.Unmarshal(res.Msg.GetValue(), &c); err != nil {
		return nil, fmt.Errorf("drone: the checkpoint is unreadable: %w", err)
	}
	if c.Version != checkpointVersion {
		return nil, fmt.Errorf("drone: the checkpoint has version %d, this Drone reads %d", c.Version, checkpointVersion)
	}
	return &c, nil
}

// Save implements Memory.
func (m *MindMemory) Save(ctx context.Context, c Checkpoint) (string, error) {
	c.Version = checkpointVersion
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("drone: encode checkpoint: %w", err)
	}
	res, err := m.client.KV.Put(ctx, connect.NewRequest(&kvv1.PutRequest{
		Namespace: m.cfg.GetKvNamespace(), Key: m.key(), Value: raw, ContentType: "application/json", IfVersion: m.version,
	}))
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition, connect.CodeAborted, connect.CodeAlreadyExists:
			return "", ErrReplaced
		}
		return "", fmt.Errorf("drone: save checkpoint: %w", err)
	}
	v := res.Msg.GetVersion()
	m.version = &v
	return fmt.Sprintf("%s@%d", m.key(), v), nil
}

// Append implements Memory.
func (m *MindMemory) Append(ctx context.Context, e Event) error {
	if len(e.DedupKey) < len(m.cfg.GetKeyPrefix()) || e.DedupKey[:len(m.cfg.GetKeyPrefix())] != m.cfg.GetKeyPrefix() {
		return fmt.Errorf("drone: dedup key %q is outside the Run's key prefix", e.DedupKey)
	}
	res, err := m.client.Episodic.Append(ctx, connect.NewRequest(&episodicv1.AppendRequest{
		Namespace: m.cfg.GetEpisodicNamespace(), Type: "message", Role: e.Role, Payload: e.Payload,
		SessionId: m.cfg.GetSessionId(), DedupKey: e.DedupKey, Source: "hived-drone",
	}))
	if err != nil {
		return fmt.Errorf("drone: append to episodic memory: %w", err)
	}
	// A repeat returns the first event written under the key. If that says
	// something else, two writers disagree and the transcript cannot be
	// trusted.
	if !bytes.Equal(res.Msg.GetEvent().GetPayload(), e.Payload) {
		return fmt.Errorf("drone: episodic memory holds a different event under %q", e.DedupKey)
	}
	return nil
}
