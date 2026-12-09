package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/AitorConS/jerboa/internal/volume"
)

// CodeNotFound is returned when a requested resource does not exist.
const CodeNotFound = -32004

// IsNotFound identifies a missing resource without interpreting server messages.
func IsNotFound(err error) bool {
	var rpc *RPCError
	return errors.As(err, &rpc) && rpc != nil && rpc.Code == CodeNotFound
}

type VolumeCreateParams struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
}

type VolumeImportParams struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	SizeBytes int64  `json:"size_bytes"`
}

func (c *Client) VolumeImport(ctx context.Context, p VolumeImportParams, disk io.Reader) (*volume.Volume, error) {
	network, address, err := parseEndpoint(c.endpoint)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("connect for volume import: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	tail := &replyTail{conn: conn}
	enc, dec := json.NewEncoder(conn), json.NewDecoder(tail)
	if c.token != "" {
		if err := sendAuth(enc, dec, c.token); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode volume import parameters: %w", err)
	}
	if err := enc.Encode(Request{JSONRPC: "2.0", ID: 1, Method: "Volume.Import", Params: raw}); err != nil {
		return nil, fmt.Errorf("send volume import request: %w", err)
	}
	w := NewFrameWriter(conn)
	if _, err := io.Copy(w, disk); err != nil {
		return nil, refusal(conn, dec, fmt.Errorf("stream volume import: %w", err))
	}
	if err := w.Close(); err != nil {
		return nil, refusal(conn, dec, fmt.Errorf("finish volume import: %w", err))
	}
	var response Response
	tail.arm()
	if err := dec.Decode(&response); err != nil {
		return nil, fmt.Errorf("read volume import response: %w", tail.explain(err))
	}
	if response.Error != nil {
		return nil, response.Error
	}
	var result volume.Volume
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return nil, fmt.Errorf("decode imported volume: %w", err)
	}
	return &result, nil
}

func (c *Client) VolumeCreate(ctx context.Context, name string, size int64) (*volume.Volume, error) {
	var result volume.Volume
	err := c.call(ctx, "Volume.Create", VolumeCreateParams{Name: name, SizeBytes: size}, &result)
	return &result, err
}

func (c *Client) VolumeGet(ctx context.Context, name string) (*volume.Volume, error) {
	var result volume.Volume
	err := c.call(ctx, "Volume.Get", VolumeRemoveParams{Name: name}, &result)
	return &result, err
}

func (c *Client) VolumeList(ctx context.Context) ([]*volume.Volume, error) {
	var result []*volume.Volume
	err := c.call(ctx, "Volume.List", nil, &result)
	return result, err
}
