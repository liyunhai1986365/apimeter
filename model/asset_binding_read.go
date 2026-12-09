package model

import (
	"context"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Read bounded pages without holding a transaction or a connection across the
// consumer. Include id in the projection; callers retain their original scope.
func walkAssetStateRows(query *gorm.DB, visit func([]ConfigurableResourceState) error) error {
	ctx := query.Statement.Context
	lastID := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var states []ConfigurableResourceState
		if err := query.Session(&gorm.Session{}).Where("id > ?", lastID).
			Order("id").Limit(assetBindingBatchSize).Find(&states).Error; err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(states); err != nil {
			return err
		}
		if len(states) < assetBindingBatchSize {
			return ctx.Err()
		}
		lastID = states[len(states)-1].Id
	}
}

// Walk a fixed channel/account/kind in the order of the existing scope index.
// Paging by primary key made MySQL repeatedly sort the entire account range.
// Historical nonzero user/token tuples remain visible; these are not owner IDs.
// The query must contain only account/kind predicates: an unindexed owner or
// status predicate here defeats the covering GROUP BY and repeats full scans.
func walkScopedAssetStateRows(query *gorm.DB, visit func([]ConfigurableResourceState) error) error {
	if query.Dialector.Name() == common.DatabaseTypeMySQL {
		query = query.Table("? FORCE INDEX (idx_configurable_resource_state_scope)", clause.Table{Name: query.NamingStrategy.TableName("ConfigurableResourceState")})
	}
	const prefix = "channel_id, profile_id, resource_id, pre_request_id, user_id, token_id"
	var scopes []ConfigurableResourceState
	if err := query.Session(&gorm.Session{}).Select(prefix).Group(prefix).Order("user_id, token_id").Find(&scopes).Error; err != nil {
		return err
	}
	for _, scope := range scopes {
		lastKey := ""
		for {
			if err := query.Statement.Context.Err(); err != nil {
				return err
			}
			page := query.Session(&gorm.Session{}).Where("user_id = ? AND token_id = ? AND state_key > ?", scope.UserID, scope.TokenID, lastKey)
			if len(query.Statement.Selects) > 0 {
				page = page.Select(append(append([]string{}, query.Statement.Selects...), "state_key"))
			}
			var states []ConfigurableResourceState
			if err := page.Order("state_key").Limit(assetBindingBatchSize).Find(&states).Error; err != nil {
				return err
			}
			if err := visit(states); err != nil {
				return err
			}
			if len(states) < assetBindingBatchSize {
				break
			}
			lastKey = states[len(states)-1].StateKey
		}
	}
	return query.Statement.Context.Err()
}

// Recheck only the bounded set of handles about to be returned in a list page.
// No ownership or revocation result is cached across callers.
func FindScopedAssetBindingsBatchContext(ctx context.Context, channelID, userID int, scope, kind string, handles []string) ([]AssetBinding, error) {
	if len(handles) == 0 {
		return nil, nil
	}
	// Final list authorization runs after the shared scan has finished. Bound
	// its own pool wait and all query batches, even without a caller deadline.
	ctx, cancel := context.WithTimeout(ctx, AssetOperationTimeout)
	defer cancel()
	var result []AssetBinding
	db := DB.WithContext(ctx)
	for start := 0; start < len(handles); start += assetBindingBatchSize {
		var digests []string
		for _, handle := range handles[start:min(start+assetBindingBatchSize, len(handles))] {
			digests = append(digests, assetBindingKey(handle))
		}
		query := scopedAssetHandleStates(db, AssetBinding{ChannelID: channelID, Scope: scope, Kind: kind}, digests)
		prefix := ""
		if db.Dialector.Name() == common.DatabaseTypeMySQL {
			prefix = "asset_candidates."
		}
		var states []ConfigurableResourceState
		if err := query.Where(prefix+"state_value = ? AND "+prefix+"status = ?", strconv.Itoa(userID), ConfigurableResourceStateStatusActive).Find(&states).Error; err != nil {
			return nil, err
		}
		bindings, err := decodeAssetBindings(states)
		if err != nil {
			return nil, err
		}
		active, err := filterActiveAssetBindings(db, bindings)
		if err != nil {
			return nil, err
		}
		result = append(result, active...)
	}
	return result, nil
}

// Resolve canonical identities using the existing complete scope index;
// querying by profile + handle alone cannot seek into that index.
func scopedAssetHandleStates(db *gorm.DB, binding AssetBinding, handles []string) *gorm.DB {
	kinds := []string{binding.Kind}
	if assetBindingKind(binding.Kind) == "asset" {
		kinds = []string{"asset", "task"}
	}
	query := assetHandleCandidateQueryScoped(db, kinds, handles, &binding)
	if db.Dialector.Name() == common.DatabaseTypeMySQL {
		query = query.Select("asset_candidates.*")
	}
	return query
}

// Enumerate distinct prefixes of the existing unique index with MySQL's loose
// index scan, then seek each complete scope + digest. Filtering only by handle
// scans every asset and mutex entry because channel/account are not yet known.
// This remains a live query across all accounts, not an authorization cache.
func assetHandleCandidateQuery(db *gorm.DB, kinds, digests []string) *gorm.DB {
	return assetHandleCandidateQueryScoped(db, kinds, digests, nil)
}

func assetHandleCandidateQueryScoped(db *gorm.DB, kinds, digests []string, scope *AssetBinding) *gorm.DB {
	query := db.Model(&ConfigurableResourceState{})
	if len(kinds) == 0 || len(digests) == 0 {
		return query.Where("1 = 0")
	}
	if db.Dialector.Name() != common.DatabaseTypeMySQL {
		query = query.Where("channel_id > 0 AND profile_id = ? AND resource_id IN ? AND state_key IN ?", assetBindingProfile, kinds, digests)
		if scope != nil {
			query = query.Where("channel_id = ? AND pre_request_id = ?", scope.ChannelID, scope.Scope)
		}
		return query
	}
	const prefix = "channel_id, profile_id, resource_id, pre_request_id, user_id, token_id"
	scopes := db.Session(&gorm.Session{NewDB: true}).Model(&ConfigurableResourceState{}).
		Select(prefix).Where("channel_id > 0 AND profile_id = ? AND resource_id IN ?", assetBindingProfile, kinds).Group(prefix)
	if scope != nil {
		scopes = scopes.Where("channel_id = ? AND pre_request_id = ?", scope.ChannelID, scope.Scope)
	}
	selects, args := make([]string, len(digests)), make([]any, len(digests))
	for i, digest := range digests {
		selects[i], args[i] = "SELECT ? AS digest", digest
	}
	wanted := clause.Expr{SQL: strings.Join(selects, " UNION ALL "), Vars: args}
	// An IN list on state_key after the scope join only uses the first six
	// columns on MySQL 5.7. Equality to a derived digest row uses all seven,
	// including when discovering several aliases in one registration.
	table := db.NamingStrategy.TableName("ConfigurableResourceState")
	return query.Table("(?) AS asset_handles STRAIGHT_JOIN (?) AS asset_scopes STRAIGHT_JOIN ? AS asset_candidates FORCE INDEX (idx_configurable_resource_state_scope) ON "+
		"asset_candidates.channel_id = asset_scopes.channel_id AND asset_candidates.profile_id = asset_scopes.profile_id AND "+
		"asset_candidates.resource_id = asset_scopes.resource_id AND asset_candidates.pre_request_id = asset_scopes.pre_request_id AND "+
		"asset_candidates.user_id = asset_scopes.user_id AND asset_candidates.token_id = asset_scopes.token_id AND asset_candidates.state_key = asset_handles.digest",
		wanted, scopes, clause.Table{Name: table})
}

func assetHandleCandidateIDs(db *gorm.DB, kinds, digests []string) ([]int, error) {
	var ids []int
	err := assetHandleCandidateQuery(db, kinds, digests).Pluck("id", &ids).Error
	return ids, err
}

// Enumerating existing scope tuples also includes historical nonzero user/token
// columns, without losing full-key seeks on MySQL or scanning other accounts.
func scopedOwnedAssetStates(db *gorm.DB, binding AssetBinding, activeOnly bool) ([]ConfigurableResourceState, error) {
	query := scopedAssetHandleStates(db, binding, []string{assetBindingKey(binding.ID)})
	prefix := ""
	if db.Dialector.Name() == common.DatabaseTypeMySQL {
		prefix = "asset_candidates."
	}
	query = query.Where(prefix+"state_value = ?", strconv.Itoa(binding.UserID))
	if activeOnly {
		query = query.Where(prefix+"status = ?", ConfigurableResourceStateStatusActive)
	}
	var states []ConfigurableResourceState
	err := query.Find(&states).Error
	return states, err
}

// Look up the exact kind/handle across historical user/token tuples. Do not
// filter owner or status: a conflicting or revoked row must prevent insertion.
// New registrations still use zero tuples, while existing rows keep their keys.
func findStoredAssetBinding(db *gorm.DB, binding AssetBinding, handle string) (*ConfigurableResourceState, error) {
	query := assetHandleCandidateQueryScoped(db, []string{binding.Kind}, []string{assetBindingKey(handle)}, &binding)
	if db.Dialector.Name() == common.DatabaseTypeMySQL {
		query = query.Select("asset_candidates.*")
	}
	var states []ConfigurableResourceState
	if err := query.Limit(2).Find(&states).Error; err != nil {
		return nil, err
	}
	if len(states) > 1 {
		return nil, ErrAssetNotOwned // Do not silently choose an ambiguous owner.
	}
	if len(states) == 0 {
		return nil, nil
	}
	return &states[0], nil
}

// FindScopedAssetBindingsContext resolves response metadata after the caller
// has selected a channel/account; other accounts cannot supply group metadata.
func FindScopedAssetBindingsContext(ctx context.Context, channelID, userID int, scope, kind, handle string) ([]AssetBinding, error) {
	states, err := scopedOwnedAssetStates(DB.WithContext(ctx), AssetBinding{ChannelID: channelID, UserID: userID, Scope: scope, Kind: kind, ID: handle}, true)
	if err != nil {
		return nil, err
	}
	bindings, err := decodeAssetBindings(states)
	if err != nil {
		return nil, err
	}
	active, err := filterActiveAssetBindings(DB.WithContext(ctx), bindings)
	if err == nil && len(bindings) > 0 && len(active) == 0 {
		return nil, ErrAssetRevoked
	}
	return active, err
}

// AssetPollBindingUnchanged verifies an ordinary detail response against one
// fresh database snapshot. Aliases, old relationship formats and changes are
// handled by the regular registration path. The caller's binding is only a hint.
func AssetPollBindingUnchanged(ctx context.Context, known AssetBinding, checkGroup bool) (bool, error) {
	if (known.Kind != "asset" && known.Kind != "group") || known.CanonicalID != known.ID || known.ExpiresAt != 0 {
		return false, nil
	}
	kinds := []string{known.Kind}
	handle := assetBindingKey(known.ID)
	digests := []string{handle}
	groupHandle := assetBindingKey(known.GroupID)
	if checkGroup {
		kinds = append(kinds, "group")
		digests = append(digests, groupHandle)
	}
	db := DB.WithContext(ctx)
	owners := assetHandleCandidateQueryScoped(db, kinds, digests, &known)
	if db.Dialector.Name() == common.DatabaseTypeMySQL {
		owners = owners.Select("asset_candidates.*")
	}
	keys := assetLifecycleKeys(known)
	identities := assetIdentityStates(db, keys)
	var rows []ConfigurableResourceState
	if err := db.Table("(? UNION ALL ?) AS poll_rows", owners, identities).Find(&rows).Error; err != nil {
		return false, err
	}

	// Only accept a complete canonical family with the expected direct parent.
	// Additional parents (including historical aliases) need full traversal.
	owner := strconv.Itoa(known.UserID)
	foundHandle, foundGroup, checked := false, false, 0
	for _, row := range rows {
		if row.ProfileID == assetBindingLockProfile {
			if row.Status != ConfigurableResourceStateStatusActive || row.StateValue != assetLifecycleRelated {
				return false, nil
			}
			var metadata assetIdentityMetadata
			if err := common.UnmarshalJsonStr(row.Metadata, &metadata); err != nil {
				return false, err
			}
			if row.StateKey == keys[0] && known.Kind == "asset" && known.GroupID != "" {
				if len(metadata.Parents) != 1 || metadata.Parents[0] != known.GroupID {
					return false, nil
				}
			} else if len(metadata.Parents) != 0 {
				return false, nil
			}
			checked++
			continue
		}
		isHandle := row.ResourceID == known.Kind && row.StateKey == handle
		isGroup := checkGroup && row.ResourceID == "group" && row.StateKey == groupHandle
		if !isHandle && !isGroup {
			continue
		}
		if row.StateValue != owner || row.Status != ConfigurableResourceStateStatusActive {
			return false, nil
		}
		var stored AssetBinding
		if err := common.UnmarshalJsonStr(row.Metadata, &stored); err != nil {
			return false, err
		}
		if isHandle {
			if foundHandle || stored != known {
				return false, nil
			}
			foundHandle = true
		} else {
			if foundGroup || stored.ID != known.GroupID || stored.CanonicalID != known.GroupID ||
				stored.UserID != known.UserID || stored.ChannelID != known.ChannelID || stored.Scope != known.Scope ||
				stored.Kind != "group" || stored.ExpiresAt != 0 || (stored.Project != "" && stored.Project != known.Project) {
				return false, nil
			}
			foundGroup = true
		}
	}
	// A provider group may have no local ownership row. In that case there is
	// no project or alias to resolve; its active identity is still required.
	return foundHandle && checked == len(keys), nil
}

// Batch global conflict checks for the entire alias set after acquiring its
// handle mutexes. Claims must still check other channels and account scopes.
func assetRegistrationStates(db *gorm.DB, bindings []AssetBinding) (map[string][]ConfigurableResourceState, error) {
	kindSet, digestSet := make(map[string]bool), make(map[string]bool)
	for _, binding := range bindings {
		kindSet[binding.Kind] = true
		if assetBindingKind(binding.Kind) == "asset" {
			kindSet["asset"], kindSet["task"] = true, true
		}
		digestSet[assetBindingKey(binding.ID)] = true
	}
	kinds, digests := make([]string, 0, len(kindSet)), make([]string, 0, len(digestSet))
	for kind := range kindSet {
		kinds = append(kinds, kind)
	}
	for digest := range digestSet {
		digests = append(digests, digest)
	}
	states := make(map[string][]ConfigurableResourceState)
	for start := 0; start < len(digests); start += assetBindingBatchSize {
		ids, err := assetHandleCandidateIDs(db, kinds, digests[start:min(start+assetBindingBatchSize, len(digests))])
		if err != nil {
			return nil, err
		}
		for offset := 0; offset < len(ids); offset += assetBindingBatchSize {
			var batch []ConfigurableResourceState
			if err := db.Select("channel_id", "resource_id", "pre_request_id", "state_key", "state_value", "status").
				Where("id IN ?", ids[offset:min(offset+assetBindingBatchSize, len(ids))]).Find(&batch).Error; err != nil {
				return nil, err
			}
			for _, state := range batch {
				key := assetBindingLockKey(state.ResourceID, state.StateKey)
				states[key] = append(states[key], state)
			}
		}
	}
	return states, nil
}

// Complete unchanged bindings need no transaction or row locks. Missing legacy
// relationships are repaired separately without rewriting ownership. A poll
// cannot revive concurrent deletion; repairs revalidate under the writers' locks.
func assetBindingsCurrent(db *gorm.DB, bindings []AssetBinding) (bool, error) {
	var existingBindings []AssetBinding
	families := make(map[string]string)
	for _, binding := range bindings {
		stored, err := findStoredAssetBinding(db, binding, binding.ID)
		if err != nil {
			return false, err
		}
		if stored == nil {
			return false, nil
		}
		if stored.StateValue != strconv.Itoa(binding.UserID) {
			return false, ErrAssetNotOwned
		}
		if stored.Status != ConfigurableResourceStateStatusActive {
			return false, ErrAssetRevoked
		}
		var existing AssetBinding
		if err := common.UnmarshalJsonStr(stored.Metadata, &existing); err != nil {
			return false, err
		}
		if binding.Kind == "session" {
			if binding.SessionGroupID != "" {
				if existing.ExpiresAt <= common.GetTimestamp() || existing.SessionName != binding.SessionName ||
					(existing.SessionGroupID != "" && existing.SessionGroupID != binding.SessionGroupID) {
					return false, ErrAssetNotOwned
				}
				if existing.SessionGroupID == "" {
					return false, nil
				}
			}
			continue
		}
		if existing.GroupType != "" && binding.GroupType != "" && existing.GroupType != binding.GroupType {
			return false, ErrAssetNotOwned
		}
		if existing.GroupType == "" && binding.GroupType != "" {
			return false, nil
		}
		if (existing.Project != "" && binding.Project != "" && existing.Project != binding.Project) ||
			(existing.GroupID != "" && binding.GroupID != "" && existing.GroupID != binding.GroupID) {
			return false, ErrAssetNotOwned
		}
		if (existing.Project == "" && binding.Project != "") || (existing.GroupID == "" && binding.GroupID != "") {
			return false, nil
		}
		family := assetLifecycleKey(binding, binding.Kind, assetCanonicalID(binding))
		canonical := assetCanonicalID(existing)
		if previous, ok := families[family]; ok && previous != canonical {
			return false, ErrAssetNotOwned
		}
		families[family] = canonical
		existingBindings = append(existingBindings, existing)
	}
	active, err := filterActiveAssetBindings(db, existingBindings)
	if err != nil {
		return false, err
	}
	if len(active) != len(existingBindings) {
		return false, ErrAssetRevoked
	}
	return true, nil
}
