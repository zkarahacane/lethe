// Package mapping — bolt.go implements all Store methods on BoltStore.
package mapping

import (
	"fmt"

	bolt "go.etcd.io/bbolt"

	"github.com/zkarahacane/lethe/internal/types"
)

// Category is re-exported from types for use by mapping consumers without
// requiring them to import internal/types directly.
type Category = types.Category

// Re-export category constants.
const (
	CategoryFQDN      = types.CategoryFQDN
	CategoryIPv4      = types.CategoryIPv4
	CategoryNamespace = types.CategoryNamespace
	CategoryHostname  = types.CategoryHostname
	CategoryTerm      = types.CategoryTerm
)

// allCategories is the ordered list of all known categories for iteration.
// The bbolt read paths (Get, GetReverse, List) iterate this fixed list, so a
// new category MUST be registered here to be readable — Put creates buckets on
// demand, but reads only look at the categories enumerated below.
var allCategories = []types.Category{
	types.CategoryFQDN,
	types.CategoryIPv4,
	types.CategoryNamespace,
	types.CategoryHostname,
	types.CategoryTerm,
}

// fwdBucket returns the forward bucket name for a given category.
// Convention: "<category>:fwd"
func fwdBucket(cat types.Category) []byte {
	return []byte(string(cat) + ":fwd")
}

// revBucket returns the reverse bucket name for a given category.
// Convention: "<category>:rev"
func revBucket(cat types.Category) []byte {
	return []byte(string(cat) + ":rev")
}

// Get retrieves the fake value for an original value across all category forward buckets.
// CRITICAL: byte slices from b.Get() are only valid inside the transaction closure.
// string(v) forces a heap copy — safe outside the transaction (bbolt Pitfall 4).
func (s *BoltStore) Get(original string) (fake string, found bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		for _, cat := range allCategories {
			fwd := tx.Bucket(fwdBucket(cat))
			if fwd == nil {
				continue
			}
			v := fwd.Get([]byte(original))
			if v != nil {
				fake = string(v) // string() forces heap copy — safe outside transaction
				found = true
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return "", false, fmt.Errorf("mapping: get %q: %w", original, err)
	}
	return fake, found, nil
}

// GetReverse retrieves the original value for a fake value by iterating all category
// reverse buckets. Used during deanonymization.
// CRITICAL: byte slices copied via string() inside the transaction (bbolt Pitfall 4).
func (s *BoltStore) GetReverse(fake string) (original string, found bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		for _, cat := range allCategories {
			rev := tx.Bucket(revBucket(cat))
			if rev == nil {
				continue
			}
			v := rev.Get([]byte(fake))
			if v != nil {
				original = string(v) // string() forces heap copy — safe outside transaction
				found = true
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return "", false, fmt.Errorf("mapping: get reverse %q: %w", fake, err)
	}
	return original, found, nil
}

// Put stores a forward (original→fake) and reverse (fake→original) mapping atomically
// in a single Update transaction.
//
// Bijection enforcement (ENG-04, T-01-03): if the fake value already exists in ANY
// category reverse bucket with a DIFFERENT original, the insert is rejected with a
// "bijection violation" error. Two originals cannot share one fake value — the
// check is global across all categories so a fake collision between, say, an
// FQDN entry and a Hostname entry is also rejected. Defense in depth: the
// engine layer (getOrGenerate) also checks via GetReverse before calling Put,
// but the storage layer must defend the invariant in isolation so any consumer
// (test, debug tool, future plan-import path) using BoltStore directly cannot
// punch a hole in the invariant.
//
// MAP-04: both buckets are written in the same transaction — ACID guarantee.
// The cross-category scan runs inside the same transaction so the check is
// atomic with the write.
func (s *BoltStore) Put(original, fake string, category types.Category) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		fwd, err := tx.CreateBucketIfNotExists(fwdBucket(category))
		if err != nil {
			return fmt.Errorf("mapping: create fwd bucket: %w", err)
		}
		rev, err := tx.CreateBucketIfNotExists(revBucket(category))
		if err != nil {
			return fmt.Errorf("mapping: create rev bucket: %w", err)
		}

		// Global bijection check: no other category may already map this fake
		// to a different original. Iterating all category reverse buckets
		// inside the same transaction keeps the check atomic with the write.
		for _, c := range allCategories {
			otherRev := tx.Bucket(revBucket(c))
			if otherRev == nil {
				continue
			}
			if existing := otherRev.Get([]byte(fake)); existing != nil && string(existing) != original {
				return fmt.Errorf("mapping: bijection violation: fake %q already maps to %q in category %s", fake, string(existing), c)
			}
		}

		if err := fwd.Put([]byte(original), []byte(fake)); err != nil {
			return fmt.Errorf("mapping: put forward: %w", err)
		}
		if err := rev.Put([]byte(fake), []byte(original)); err != nil {
			return fmt.Errorf("mapping: put reverse: %w", err)
		}
		return nil
	})
}

// List returns all mapping entries across all categories.
// Each Entry carries the category field so callers can filter.
// Byte slices are copied inside the transaction cursor loop (bbolt Pitfall 4).
func (s *BoltStore) List() ([]types.Entry, error) {
	var entries []types.Entry
	err := s.db.View(func(tx *bolt.Tx) error {
		for _, cat := range allCategories {
			fwd := tx.Bucket(fwdBucket(cat))
			if fwd == nil {
				continue
			}
			catCopy := cat // capture for closure
			if ferr := fwd.ForEach(func(k, v []byte) error {
				entries = append(entries, types.Entry{
					Original: string(k), // string() forces heap copy
					Fake:     string(v),
					Category: catCopy,
				})
				return nil
			}); ferr != nil {
				return fmt.Errorf("mapping: list iterate %s: %w", cat, ferr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("mapping: list: %w", err)
	}
	return entries, nil
}

// Export returns all mapping entries as a map keyed by original value.
// Same as List() but returned as a map for O(1) lookup by callers.
func (s *BoltStore) Export() (map[string]types.Entry, error) {
	entries, err := s.List()
	if err != nil {
		return nil, err
	}
	result := make(map[string]types.Entry, len(entries))
	for _, e := range entries {
		result[e.Original] = e
	}
	return result, nil
}
