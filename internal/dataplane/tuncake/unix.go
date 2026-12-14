package tuncake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

const defaultTimeout = 5 * time.Second

// UnixClient 是 tun-cake admin JSON-line 协议客户端。
//
// 协议：每行一个 JSON 请求/响应，最大 1 MiB；op 为
// hello/describe/apply/snapshot/subscribe/ping。见 docs/DESIGN.md §6.2。
type UnixClient struct {
	mu     sync.Mutex
	socket string
	closed bool
	seq    uint64
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
}

// NewUnix 创建指向 admin socket 的客户端。
func NewUnix(socket string) *UnixClient {
	d := &net.Dialer{}
	return &UnixClient{socket: socket, dial: d.DialContext}
}

// Name 实现 dataplane.DataPlane。
func (c *UnixClient) Name() string { return "tuncake" }

// Capabilities 实现 dataplane.DataPlane：hello 协商 proto/features。
func (c *UnixClient) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, err := c.roundTripLocked(ctx, OpHello, adminRequest{})
	if err != nil {
		return apiv1.Capabilities{}, err
	}
	return capabilitiesFromResponse(resp)
}

// Apply 实现 dataplane.DataPlane：CAS、幂等键、dry-run、超时后 describe 对账。
func (c *UnixClient) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	if err := req.Validate(); err != nil {
		return public.ApplyResult{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	resp, err := c.roundTripLocked(ctx, OpApply, adminRequest{
		Generation:         req.Generation,
		ExpectedGeneration: req.ExpectedGeneration,
		IdempotencyKey:     req.IdempotencyKey,
		DryRun:             req.DryRun,
		Config:             &req.Config,
	})
	if err != nil {
		if isTimeoutOrLostResponse(err) && !req.DryRun {
			return c.reconcileAfterTimeoutLocked(req)
		}
		return public.ApplyResult{}, err
	}
	if resp.Error != nil {
		res := public.ApplyResult{
			AppliedGeneration: resp.AppliedGeneration,
			RequiresRestart:   resp.RequiresRestart,
			Warnings:          resp.Warnings,
			Diagnostics:       resp.Diagnostics,
		}
		if resp.Error.Code == "requires_restart" {
			res.Accepted = true
			res.RequiresRestart = true
			return res, fmt.Errorf("%w: %s", public.ErrRequiresRestart, resp.Error.Message)
		}
		return res, mapAdminError(resp.Error)
	}
	return public.ApplyResult{
		Accepted:          resp.OK,
		AppliedGeneration: resp.AppliedGeneration,
		RequiresRestart:   resp.RequiresRestart,
		Warnings:          resp.Warnings,
		Diagnostics:       resp.Diagnostics,
	}, nil
}

// Snapshot 实现 dataplane.DataPlane。
func (c *UnixClient) Snapshot(ctx context.Context) (public.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, err := c.roundTripLocked(ctx, OpSnapshot, adminRequest{})
	if err != nil {
		return public.Snapshot{}, err
	}
	if resp.Snapshot == nil {
		return public.Snapshot{}, fmt.Errorf("tuncake: snapshot response is empty")
	}
	snap := *resp.Snapshot
	if snap.Name == "" {
		snap.Name = "tuncake"
	}
	if snap.Generation == 0 {
		snap.Generation = resp.Generation
	}
	if snap.At.IsZero() {
		snap.At = time.Now()
	}
	return snap, nil
}

// Subscribe 实现 dataplane.DataPlane；admin 事件流留给后续能力位。
func (c *UnixClient) Subscribe(ctx context.Context) (<-chan public.Event, error) {
	_ = ctx
	return nil, public.ErrUnsupported
}

// Close 关闭客户端；之后所有请求返回 ErrUnavailable。
func (c *UnixClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

// reconcileAfterTimeoutLocked 用 describe 对账，绝不盲目重试 apply。
func (c *UnixClient) reconcileAfterTimeoutLocked(req public.ApplyRequest) (public.ApplyResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.roundTripLocked(ctx, OpDescribe, adminRequest{})
	if err != nil {
		return public.ApplyResult{}, fmt.Errorf("%w: apply timed out and describe failed: %v", public.ErrUnavailable, err)
	}
	gen, err := generationFromResponse(resp)
	if err != nil {
		return public.ApplyResult{}, err
	}
	switch gen {
	case req.Generation:
		return public.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
	case req.ExpectedGeneration, 0:
		return public.ApplyResult{}, fmt.Errorf("%w: generation %d is not applied", public.ErrUnavailable, req.Generation)
	default:
		return public.ApplyResult{}, fmt.Errorf("%w: data plane generation is %d, want %d or %d",
			public.ErrConflict, gen, req.ExpectedGeneration, req.Generation)
	}
}

func (c *UnixClient) roundTripLocked(ctx context.Context, op string, payload adminRequest) (adminResponse, error) {
	if c.socket == "" {
		return adminResponse{}, fmt.Errorf("%w: empty admin socket", public.ErrUnavailable)
	}
	if c.closed {
		return adminResponse{}, fmt.Errorf("%w: client is closed", public.ErrUnavailable)
	}
	if c.dial == nil {
		return adminResponse{}, fmt.Errorf("%w: no dialer", public.ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(defaultTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	conn, err := c.dial(dialCtx, "unix", c.socket)
	if err != nil {
		return adminResponse{}, fmt.Errorf("%w: dial %s: %w", public.ErrUnavailable, c.socket, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)

	c.seq++
	payload.Proto = AdminProto
	payload.Op = op
	payload.ID = fmt.Sprintf("cc-%d", c.seq)
	line, err := json.Marshal(payload)
	if err != nil {
		return adminResponse{}, fmt.Errorf("tuncake: encode %s: %w", op, err)
	}
	if len(line) > public.MaxMessageBytes {
		return adminResponse{}, fmt.Errorf("tuncake: %s request exceeds %d bytes", op, public.MaxMessageBytes)
	}
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return adminResponse{}, fmt.Errorf("%w: write %s: %w", public.ErrUnavailable, op, err)
	}

	reader := bufio.NewReaderSize(io.LimitReader(conn, public.MaxMessageBytes+1), 4096)
	raw, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return adminResponse{}, fmt.Errorf("%w: read %s: %w", public.ErrUnavailable, op, err)
	}
	if len(raw) > public.MaxMessageBytes {
		return adminResponse{}, fmt.Errorf("tuncake: %s response exceeds %d bytes", op, public.MaxMessageBytes)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return adminResponse{}, fmt.Errorf("%w: empty %s response", public.ErrUnavailable, op)
	}
	var resp adminResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return adminResponse{}, fmt.Errorf("tuncake: decode %s: %w", op, err)
	}
	if resp.ID != "" && resp.ID != payload.ID {
		return adminResponse{}, fmt.Errorf("tuncake: response id %q does not match %q", resp.ID, payload.ID)
	}
	if resp.Proto != 0 && resp.Proto != AdminProto {
		return adminResponse{}, fmt.Errorf("%w: tun-cake proto %d, want %d", public.ErrUnsupported, resp.Proto, AdminProto)
	}
	if resp.Error != nil && resp.Error.Code != "requires_restart" {
		return resp, mapAdminError(resp.Error)
	}
	return resp, nil
}

func capabilitiesFromResponse(resp adminResponse) (apiv1.Capabilities, error) {
	if resp.Capabilities != nil {
		caps := *resp.Capabilities
		if caps.Name == "" {
			caps.Name = "tuncake"
		}
		if err := caps.Validate(); err != nil {
			return apiv1.Capabilities{}, fmt.Errorf("%w: %v", public.ErrUnsupported, err)
		}
		return caps, nil
	}
	caps := apiv1.Capabilities{
		Name:       "tuncake",
		Version:    resp.Version,
		Proto:      resp.Proto,
		Generation: resp.Generation,
		Features:   resp.Features,
		Tins:       resp.Tins,
		TinOrder:   resp.TinOrder,
	}
	if caps.Proto == 0 {
		caps.Proto = AdminProto
	}
	if err := caps.Validate(); err != nil {
		return apiv1.Capabilities{}, fmt.Errorf("%w: %v", public.ErrUnsupported, err)
	}
	return caps, nil
}

func generationFromResponse(resp adminResponse) (uint64, error) {
	if resp.Capabilities != nil {
		return resp.Capabilities.Generation, nil
	}
	if resp.Generation != 0 {
		return resp.Generation, nil
	}
	if resp.AppliedGeneration != 0 {
		return resp.AppliedGeneration, nil
	}
	return 0, nil
}

func mapAdminError(e *adminError) error {
	if e == nil {
		return nil
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = e.Code
	}
	var base error
	switch e.Code {
	case "conflict", "generation_conflict":
		base = public.ErrConflict
	case "unavailable", "timeout", "busy", "retryable":
		base = public.ErrUnavailable
	case "unsupported", "unknown_op", "bad_proto":
		base = public.ErrUnsupported
	case "requires_restart", "structural_change":
		base = public.ErrRequiresRestart
	default:
		base = public.ErrRejected
	}
	err := fmt.Errorf("%w: %s", base, msg)
	if e.Retryable {
		err = fmt.Errorf("%w: retryable: %s", public.ErrUnavailable, msg)
	}
	return err
}

func isTimeoutOrLostResponse(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
		return true
	}
	var nerr net.Error
	return errors.As(err, &nerr) && nerr.Timeout()
}
