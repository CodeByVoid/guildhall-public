package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
)

// deterministicProtoCodec wraps connectproto.BinaryCodec so MarshalWrite uses deterministic
// protobuf serialization (sorting map keys), guaranteeing byte-for-byte identical responses on
// idempotent replays.
type deterministicProtoCodec struct {
	inner *connectproto.BinaryCodec
}

func newDeterministicProtoCodec() connect.StableCodec {
	return &deterministicProtoCodec{inner: connectproto.NewBinaryCodec()}
}

func (c *deterministicProtoCodec) Name() string   { return c.inner.Name() }
func (c *deterministicProtoCodec) IsBinary() bool { return c.inner.IsBinary() }

func (c *deterministicProtoCodec) MarshalWrite(ctx context.Context, dst io.Writer, msg any) error {
	return c.inner.MarshalWriteStable(ctx, dst, msg)
}

func (c *deterministicProtoCodec) MarshalWriteStable(ctx context.Context, dst io.Writer, msg any) error {
	return c.inner.MarshalWriteStable(ctx, dst, msg)
}

func (c *deterministicProtoCodec) UnmarshalRead(ctx context.Context, src io.Reader, msg any) error {
	return c.inner.UnmarshalRead(ctx, src, msg)
}

// deterministicJSONCodec wraps connectproto.JSONCodec and compacts the JSON output, eliminating
// google.golang.org/protobuf/encoding/protojson's intentional random spacing after colons so JSON
// Connect responses are 100% byte-for-byte deterministic across idempotent replays.
type deterministicJSONCodec struct {
	inner *connectproto.JSONCodec
}

func newDeterministicJSONCodec() connect.StableCodec {
	return &deterministicJSONCodec{inner: connectproto.NewJSONCodec()}
}

func (c *deterministicJSONCodec) Name() string   { return c.inner.Name() }
func (c *deterministicJSONCodec) IsBinary() bool { return c.inner.IsBinary() }

func (c *deterministicJSONCodec) MarshalWrite(ctx context.Context, dst io.Writer, msg any) error {
	return c.marshalCompact(ctx, dst, msg)
}

func (c *deterministicJSONCodec) MarshalWriteStable(ctx context.Context, dst io.Writer, msg any) error {
	return c.marshalCompact(ctx, dst, msg)
}

func (c *deterministicJSONCodec) marshalCompact(ctx context.Context, dst io.Writer, msg any) error {
	var raw bytes.Buffer
	if err := c.inner.MarshalWrite(ctx, &raw, msg); err != nil {
		return err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw.Bytes()); err != nil {
		_, werr := dst.Write(raw.Bytes())
		return werr
	}
	_, err := dst.Write(compact.Bytes())
	return err
}

func (c *deterministicJSONCodec) UnmarshalRead(ctx context.Context, src io.Reader, msg any) error {
	return c.inner.UnmarshalRead(ctx, src, msg)
}
