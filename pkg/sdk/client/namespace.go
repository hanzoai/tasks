package client

import (
	"context"
	"errors"
	"time"
)

// Namespace mirrors schema/tasks.zap Namespace.
type Namespace struct {
	Info   NamespaceInfo
	Config NamespaceConfig
}

// NamespaceInfo mirrors schema/tasks.zap NamespaceInfo.
type NamespaceInfo struct {
	Name        string
	State       NamespaceState
	Description string
	OwnerEmail  string
	ID          string
}

// NamespaceConfig mirrors schema/tasks.zap NamespaceConfig.
type NamespaceConfig struct {
	Retention time.Duration
}

// NamespaceState mirrors the Int8 state enum.
type NamespaceState int8

const (
	NamespaceStateUnspecified NamespaceState = 0
	NamespaceStateRegistered  NamespaceState = 1
	NamespaceStateDeprecated  NamespaceState = 2
	NamespaceStateDeleted     NamespaceState = 3
)

// RegisterNamespaceRequest is the argument to RegisterNamespace. The server
// applies its own retention, so Retention is not sent.
type RegisterNamespaceRequest struct {
	Name        string
	Description string
	OwnerEmail  string
	Retention   time.Duration
}

// ListNamespacesResponse is returned by ListNamespaces.
type ListNamespacesResponse struct {
	Namespaces    []Namespace
	NextPageToken []byte
}

// RegisterNamespace implements Client.
func (c *clientImpl) RegisterNamespace(ctx context.Context, req *RegisterNamespaceRequest) error {
	if req == nil || req.Name == "" {
		return errors.New("hanzo/tasks/client: namespace name is required")
	}
	return c.roundTrip(ctx, opRegisterNamespace, req, nil)
}

// DescribeNamespace implements Client.
func (c *clientImpl) DescribeNamespace(ctx context.Context, name string) (*Namespace, error) {
	if name == "" {
		return nil, errors.New("hanzo/tasks/client: namespace name is required")
	}
	var out Namespace
	if err := c.roundTrip(ctx, opDescribeNamespace, &NamespaceRequest{Namespace: name}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListNamespaces implements Client.
func (c *clientImpl) ListNamespaces(ctx context.Context, pageSize int32, nextPageToken []byte) (*ListNamespacesResponse, error) {
	var resp ListNamespacesResponse
	if err := c.roundTrip(ctx, opListNamespaces, &NamespaceRequest{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
