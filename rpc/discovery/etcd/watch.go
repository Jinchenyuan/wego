package etcd

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Watch starts from a linearizable snapshot. A revisioned stream covers
// changes made while the initial snapshot was being published. A periodic
// refresh also detects a silent partition in the underlying watch stream.
func (r *Registry) Watch(ctx context.Context, service string, publish func([]discovery.Instance)) error {
	if !discovery.ValidName(service) || publish == nil {
		return discovery.ErrInvalidInstance
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.client.Ctx().Err(); err != nil {
			return err
		}
		getCtx, cancel := context.WithTimeout(ctx, r.timeout)
		path := servicePrefix(service)
		resp, err := r.client.Get(getCtx, path, clientv3.WithPrefix())
		cancel()
		if err != nil {
			return err
		}
		items := make(map[string]discovery.Instance, len(resp.Kvs))
		for _, kv := range resp.Kvs {
			apply(items, service, string(kv.Key), kv.Value, kv.Lease)
		}
		publish(slices.Collect(maps.Values(items)))
		err = r.stream(ctx, service, resp.Header.Revision+1, items, publish)
		if err != nil {
			return err
		}
	}
}

func (r *Registry) stream(parent context.Context, service string, rev int64, items map[string]discovery.Instance, publish func([]discovery.Instance)) error {
	ctx, cancel := context.WithTimeout(clientv3.WithRequireLeader(parent), 15*time.Second)
	defer cancel()
	changes := r.client.Watch(ctx, servicePrefix(service), clientv3.WithPrefix(), clientv3.WithRev(rev))
	for {
		select {
		case <-ctx.Done():
			return parent.Err()
		case <-r.client.Ctx().Done():
			return r.client.Ctx().Err()
		case change, ok := <-changes:
			if ctx.Err() != nil {
				return parent.Err()
			}
			if !ok {
				return io.ErrUnexpectedEOF
			}
			if change.CompactRevision != 0 {
				return nil
			}
			if err := change.Err(); err != nil {
				return err
			}
			if len(change.Events) == 0 {
				continue
			}
			for _, e := range change.Events {
				k := string(e.Kv.Key)
				if e.Type == clientv3.EventTypeDelete {
					delete(items, k)
					continue
				}
				apply(items, service, k, e.Kv.Value, e.Kv.Lease)
			}
			publish(slices.Collect(maps.Values(items)))
		}
	}
}

// Only well-formed lease-backed records whose identity matches their key
// can become dial targets. A malformed replacement removes the old address.
func apply(items map[string]discovery.Instance, service, k string, data []byte, lease int64) {
	var n discovery.Instance
	if lease == 0 || json.Unmarshal(data, &n) != nil || n.Service != service || n.Validate() != nil || key(n) != k {
		delete(items, k)
		return
	}
	items[k] = n
}
