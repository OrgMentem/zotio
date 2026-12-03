// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// UpsertReadCacheContext caches read-plane rows without replacing confirmed
// local edits or resurrecting permanent deletions. Only sync reconciles these
// markers. Marker reads and cache writes share one transaction and write lock.
func (s *Store) UpsertReadCacheContext(ctx context.Context, resourceType string, items []json.RawMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	prepared := make([]preparedResourceItem, 0, len(items))
	for _, raw := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if row, ok, _ := prepareResourceItem(resourceType, raw); ok {
			prepared = append(prepared, row)
		}
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting read-cache transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, item := range prepared {
		if resourceType == "items" || resourceType == "items-trash" {
			// Lifecycle reconciliation can remove the row under either resource,
			// so a marker for either one protects the item from cache publication.
			var pending bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM pending_writes WHERE id = ? AND resource_type IN ('items', 'items-trash')
			)`, item.id).Scan(&pending); err != nil {
				return fmt.Errorf("reading pending write for %s/%s: %w", resourceType, item.id, err)
			}
			if pending {
				continue
			}
		}
		if s.upsertBatchHook != nil {
			s.upsertBatchHook()
		}
		written, err := s.upsertGenericResourceTx(ctx, tx, resourceType, item.id, item.data, item.obj)
		if err != nil {
			return fmt.Errorf("caching %s/%s: %w", resourceType, item.id, err)
		}
		if err := reconcileItemLifecycleTx(ctx, tx, resourceType, item.id, written, item.obj); err != nil {
			return fmt.Errorf("reconciling cached %s/%s: %w", resourceType, item.id, err)
		}
	}
	return tx.Commit()
}
