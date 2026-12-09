package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const assetAccessContextKey = "asset_access_request"

var errAssetStateUnavailable = errors.New("asset ownership state is unavailable; contact the administrator")

type assetOperation struct{ kind, action string }
type assetReference struct{ kind, id string }
type assetAccessRequest struct {
	op       assetOperation
	refs     []assetReference
	pending  []assetReference
	bindings []model.AssetBinding
	channel  *model.Channel
	profile  *configurable.Profile
	resource *configurable.ResourceConfig
	scope    string
	project  string
	groupID  string
	input    gjson.Result
	list     *assetListPagination
	creation *model.ConfigurableResourceState
}

// Every asset resource, including inherited profiles, uses this shared policy.
// Unrecognized future asset operations fail closed until their semantics are
// specified here; provider transport/response mappings stay in the profiles.
func assetResourceOperation(id string) (assetOperation, bool) {
	operations := map[string]assetOperation{
		"yh_uploads_create": {"batch", "create"}, "yh_uploads_get": {"batch", "get"},
		"asset_groups_create": {"group", "create"}, "asset_groups_list": {"group", "list"},
		"asset_groups_get": {"group", "get"}, "asset_group_detail": {"group", "get"},
		"asset_groups_update": {"group", "update"}, "asset_groups_delete": {"group", "delete"},
		"assets_create": {"asset", "create"}, "assets_upload": {"asset", "create"},
		"material_assets": {"asset", "create"}, "max_assets_create": {"asset", "create"},
		"assets_list": {"asset", "list"}, "material_assets_list": {"asset", "list"},
		"assets_content": {"asset", "get"}, "assets_get": {"asset", "get"}, "asset_detail": {"asset", "get"},
		"asset_query": {"asset", "get"}, "material_asset_detail": {"asset", "get"}, "max_assets_get": {"asset", "get"},
		"assets_update": {"asset", "update"}, "assets_delete": {"asset", "delete"},
		"asset_delete": {"asset", "delete"}, "material_asset_delete": {"asset", "delete"},
		"liveness_session_create": {"session", "create"}, "liveness_group_exchange": {"session", "exchange"},
	}
	op, ok := operations[id]
	return op, ok
}

func assetAccessError(c *gin.Context, status int, code string, err error) {
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": err.Error()}})
}

// Reject ambiguous objects before different JSON parsers can disagree about
// which occurrence of an ID/filter is being authorized and forwarded.
func validateAssetJSON(value gjson.Result, depth int) error {
	if depth > 128 {
		return fmt.Errorf("asset JSON nesting exceeds 128 levels")
	}
	if !value.IsObject() && !value.IsArray() {
		return nil
	}
	keys := map[string]bool{}
	var err error
	value.ForEach(func(key, item gjson.Result) bool {
		if value.IsObject() {
			name := strings.ToLower(key.String())
			if keys[name] {
				err = fmt.Errorf("duplicate asset JSON field")
				return false
			}
			keys[name] = true
		}
		err = validateAssetJSON(item, depth+1)
		return err == nil
	})
	return err
}

func assetRequestInput(c *gin.Context) (gjson.Result, error) {
	if c.Request.Body == nil || c.Request.ContentLength == 0 {
		return gjson.Parse("{}"), nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return gjson.Result{}, err
	}
	body, err := storage.Bytes()
	if err != nil {
		return gjson.Result{}, err
	}
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return gjson.Result{}, fmt.Errorf("asset body must be a JSON object")
	}
	input := gjson.ParseBytes(body)
	return input, validateAssetJSON(input, 0)
}

func assetProjectField(name string) bool {
	return strings.EqualFold(name, "ProjectName") || strings.EqualFold(name, "project_name")
}

// Check every supported spelling before forwarding a single canonical field.
// Blank projects inherit the resource's project, then the channel default.
func assetRequestProject(query url.Values, inputs ...gjson.Result) (string, error) {
	project, seen := "", false
	add := func(value string) error {
		if seen {
			return fmt.Errorf("ProjectName must be supplied only once across body and query")
		}
		seen, project = true, strings.TrimSpace(value)
		return nil
	}
	for _, input := range inputs {
		var err error
		input.ForEach(func(key, value gjson.Result) bool {
			if !assetProjectField(key.String()) {
				return true
			}
			if value.Type != gjson.String {
				err = fmt.Errorf("ProjectName must be a string")
			} else {
				err = add(value.String())
			}
			return err == nil
		})
		if err != nil {
			return "", err
		}
	}
	for key, values := range query {
		if assetProjectField(key) {
			for _, value := range values {
				if err := add(value); err != nil {
					return "", err
				}
			}
		}
	}
	return project, nil
}

// Ordinary groups are flat. Discard an extra GroupId before both routing
// and forwarding so it cannot select an existing group or its channel.
func stripCreateGroupID(c *gin.Context, input gjson.Result) (gjson.Result, error) {
	isGroupID := func(name string) bool {
		return strings.EqualFold(name, "GroupId") || strings.EqualFold(name, "group_id")
	}
	query := c.Request.URL.Query()
	for name := range query {
		if isGroupID(name) {
			query.Del(name)
			c.Request.URL.RawQuery = query.Encode()
		}
	}
	body := input.Raw
	for name := range input.Map() {
		if isGroupID(name) {
			var err error
			body, err = sjson.Delete(body, name)
			if err != nil {
				return input, err
			}
		}
	}
	if body != input.Raw {
		common.CleanupBodyStorage(c)
		c.Set(common.KeyRequestBody, nil)
		c.Request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
		c.Request.Body, _ = c.Request.GetBody()
		c.Request.ContentLength = int64(len(body))
		return gjson.Parse(body), nil
	}
	return input, nil
}

func newAssetAccessRequest(c *gin.Context, resource *configurable.ResourceConfig) (*assetAccessRequest, error) {
	op, ok := assetResourceOperation(resource.ID)
	if !ok {
		return nil, errUnsupportedAssetOperation
	}
	input, err := assetRequestInput(c)
	if err != nil {
		return nil, err
	}
	if resource.ID == "asset_groups_create" {
		input, err = stripCreateGroupID(c, input)
		if err != nil {
			return nil, err
		}
	}
	a := &assetAccessRequest{op: op, input: input}
	add := func(kind, id string) error {
		if id == "" {
			return nil
		}
		if kind != "session" && !validAssetHandle(id) {
			return fmt.Errorf("invalid asset resource handle")
		}
		for _, ref := range a.refs {
			if ref.kind == kind && ref.id == id {
				return nil
			}
		}
		a.refs = append(a.refs, assetReference{kind, id})
		return nil
	}
	read := func(kind string, keys ...string) error {
		for _, key := range keys {
			for name, value := range input.Map() {
				if !strings.EqualFold(name, key) {
					continue
				}
				if value.Type != gjson.String {
					return fmt.Errorf("%s must be a string", key)
				}
				if err := add(kind, value.String()); err != nil {
					return err
				}
			}
			for name, values := range c.Request.URL.Query() {
				if strings.EqualFold(name, key) {
					for _, v := range values {
						if err := add(kind, v); err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	}
	for _, param := range c.Params {
		if err := add(op.kind, param.Value); err != nil {
			return nil, err
		}
	}
	if err := read("group", "GroupId", "group_id"); err != nil {
		return nil, err
	}
	if err := read("asset", "asset_id", "AssetId"); err != nil {
		return nil, err
	}
	if err := read("task", "task_id", "TaskId"); err != nil {
		return nil, err
	}
	if err := read(op.kind, "Id", "id"); err != nil {
		return nil, err
	}
	if op.kind == "session" && op.action == "exchange" {
		if err := read("session", "BytedToken", "bytedToken", "byted_token"); err != nil {
			return nil, err
		}
	}
	for _, filterName := range []string{"Filter", "filter"} {
		filters := []gjson.Result{input.Get(filterName)}
		for _, raw := range c.QueryArray(filterName) {
			if !gjson.Valid(raw) {
				return nil, fmt.Errorf("Filter must contain valid JSON")
			}
			filters = append(filters, gjson.Parse(raw))
		}
		for _, filter := range filters {
			if !filter.Exists() {
				continue
			}
			if !filter.IsObject() {
				return nil, fmt.Errorf("Filter must be an object")
			}
			if err := validateAssetJSON(filter, 0); err != nil {
				return nil, err
			}
			for field, kind := range map[string]string{"GroupIds": "group", "Ids": op.kind, "AssetIds": "asset"} {
				ids := filter.Get(field)
				if ids.Exists() && !ids.IsArray() {
					return nil, fmt.Errorf("Filter.%s must be an array", field)
				}
				for _, id := range ids.Array() {
					if id.Type != gjson.String || id.String() == "" {
						return nil, fmt.Errorf("Filter.%s must contain resource handles", field)
					}
					if err := add(kind, id.String()); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	a.project, err = assetRequestProject(c.Request.URL.Query(), input)
	if err != nil {
		return nil, err
	}
	if op.action == "get" || op.action == "update" || op.action == "delete" || op.action == "exchange" {
		found := false
		primary := ""
		for _, ref := range a.refs {
			found = found || ref.kind == op.kind || (op.kind == "asset" && ref.kind == "task")
			if ref.kind == op.kind {
				if primary != "" && primary != ref.id {
					return nil, fmt.Errorf("conflicting resource handles")
				}
				primary = ref.id
			}
		}
		if !found {
			return nil, fmt.Errorf("resource handle is required")
		}
	}
	return a, nil
}

func assetAccountScope(ch *model.Channel, profile *configurable.Profile) (string, error) {
	return resolveAssetAccountScope(context.Background(), ch, profile, nil)
}

func resolveAssetAccountScope(ctx context.Context, ch *model.Channel, profile *configurable.Profile, scopes map[assetScopeCacheKey]string) (string, error) {
	if ctx.Err() != nil {
		return "", errAssetStateUnavailable
	}
	credential, auth := ch.Key, "channel_key"
	if cfg := assetLibrary(ch); cfg != nil && cfg.Backend != "" && cfg.Backend != "inherit" && cfg.Backend != "disabled" {
		auth = cfg.AuthMode
		if auth == "api_key" || auth == "aksk" {
			credential = ch.AssetSecret
		}
	}
	if auth == "channel_key" && ch.ChannelInfo.IsMultiKey {
		return "", fmt.Errorf("asset libraries require dedicated credentials for multi-key channels")
	}
	base := strings.TrimRight(assetBaseURL(ch), "/")
	if configurable.IsYHProfile(profile.ID) {
		base = strings.TrimSuffix(base, "/v1")
	}
	endpoint := profile.ID + "\x00" + base + "\x00" + auth
	if profile.ID == configurable.ArkCompatibleAssetBackend {
		endpoint += "\x00" + configurable.ArkCompatibleAssetEndpoint(assetLibrary(ch), "")
	}
	endpointKey := fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint)))
	cacheKey := assetScopeCacheKey{channelID: ch.Id, endpointKey: endpointKey}
	if scope, ok := scopes[cacheKey]; ok {
		return scope, nil
	}
	// Seed with the legacy scope only on first use. Credentials no longer
	// participate in matching once this endpoint has a persistent identity.
	initialScope := fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint+"\x00"+credential)))
	scope, err := model.ResolveAssetLibraryScopeContext(ctx, ch.Id, endpointKey, initialScope)
	if err != nil {
		common.SysError("resolve asset library scope: " + err.Error())
		return "", errAssetStateUnavailable
	}
	if scopes != nil {
		scopes[cacheKey] = scope
	}
	return scope, nil
}

// Resolve registered ownership before routing. Only completely unregistered
// handles need upstream verification and a one-time historical claim.
func resolveAssetAccessRoute(c *gin.Context, profileID, resourceID string) (*assetAccessRequest, error) {
	var resource *configurable.ResourceConfig
	if profileID != "" && resourceID != "" {
		if profile, ok := configurable.GetProfile(profileID); ok {
			resource, _ = profile.ResourceByID(resourceID)
		}
	} else {
		_, resource, _ = configurable.MatchResource(c.Request.Method, c.Request.URL.Path)
	}
	if resource == nil || !resource.AssetLibrary {
		return nil, nil
	}
	a, err := newAssetAccessRequest(c, resource)
	if err != nil {
		return nil, err
	}
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	if userID <= 0 {
		return nil, model.ErrAssetNotOwned
	}
	for _, ref := range a.refs {
		bindings, registered, err := model.FindAssetAccessBindingsContext(c.Request.Context(), userID, ref.kind, ref.id, a.op.action == "get")
		if err != nil {
			common.SysError("read asset binding: " + err.Error())
			return nil, errAssetStateUnavailable
		}
		if len(bindings) == 0 {
			if err := canClaimLegacyAsset(ref, registered); err != nil {
				return nil, err
			}
			a.pending = append(a.pending, ref)
			continue
		}
		var matches []model.AssetBinding
		var matchedChannel *model.Channel
		for _, binding := range bindings {
			if a.channel != nil && binding.ChannelID != a.channel.Id {
				continue
			}
			ch, err := assetChannelForRequest(c, binding.ChannelID)
			if err != nil {
				if errors.Is(err, model.ErrAssetNotOwned) {
					continue
				}
				return nil, err
			}
			profile, candidate, ok := assetResourceChannel(c, ch)
			if !ok {
				continue
			}
			scope, err := assetAccountScopeForRequest(c, ch, profile)
			if errors.Is(err, errAssetStateUnavailable) {
				return nil, err
			}
			if err != nil || scope != binding.Scope || (a.project != "" && binding.Project != "" && a.project != binding.Project) {
				continue
			}
			matches = append(matches, binding)
			matchedChannel = ch
			a.profile, a.resource = profile, candidate
		}
		if len(matches) != 1 {
			return nil, model.ErrAssetNotOwned
		}
		binding := matches[0]
		a.channel = matchedChannel
		a.scope = binding.Scope
		if a.project == "" {
			a.project = binding.Project
		}
		if ref.kind == "group" {
			a.groupID = binding.CanonicalID
		}
		a.bindings = append(a.bindings, binding)
	}
	c.Set(assetAccessContextKey, a)
	return a, nil
}

// Ownership is user-scoped. An existing handle selects its original endpoint;
// token model/group policies are not an additional asset permission boundary.
func assetResourceChannel(c *gin.Context, ch *model.Channel) (*configurable.Profile, *configurable.ResourceConfig, bool) {
	if raw, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
		id, err := parseSpecificChannelID(raw)
		if err != nil || id != ch.Id {
			return nil, nil, false
		}
	}
	profile, resource, ok := configurableResourceForChannelEndpoint(ch, c.Request.Method, c.Request.URL.Path, "")
	return profile, resource, ok && resource.AssetLibrary
}

func prepareAssetAccess(c *gin.Context, ch *model.Channel, profile *configurable.Profile, resource *configurable.ResourceConfig) error {
	if !resource.AssetLibrary {
		return nil
	}
	raw, ok := c.Get(assetAccessContextKey)
	if !ok {
		return fmt.Errorf("asset access policy was not initialized")
	}
	a := raw.(*assetAccessRequest)
	if profile.ID == configurable.ArkCompatibleAssetBackend {
		project, err := assetRequestProject(c.Request.URL.Query(), a.input)
		if err != nil {
			return err
		}
		if project != "" {
			return fmt.Errorf("ProjectName is managed by the upstream asset library; omit it from the request")
		}
	}
	scope, err := assetAccountScopeForRequest(c, ch, profile)
	if err != nil {
		return err
	}
	if a.channel != nil && (a.channel.Id != ch.Id || a.scope != scope) {
		return model.ErrAssetNotOwned
	}
	a.channel, a.profile, a.resource, a.scope = ch, profile, resource, scope
	if a.project == "" {
		a.project = assetDefaultProject(ch, profile)
	}
	for _, ref := range a.pending {
		binding, err := claimLegacyAsset(c, ch, profile, resource, ref, a.project)
		if err != nil {
			return err
		}
		a.bindings = append(a.bindings, binding)
		if a.project == "" {
			a.project = binding.Project
		}
		if ref.kind == "group" {
			a.groupID = binding.CanonicalID
		}
	}
	a.pending = nil
	if a.op.action == "list" {
		a.list, err = newAssetListPagination(c, a)
	}
	return err
}

func assetResponseSuccessful(body []byte) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() && !root.IsArray() {
		return false
	}
	return !assetResponseBusinessError(root)
}

func assetResponseBusinessError(root gjson.Result) bool {
	for _, path := range []string{"error", "Error", "ResponseMetadata.Error"} {
		if assetResponseHasError(root.Get(path)) {
			return true
		}
	}
	for _, path := range []string{"success", "Success"} {
		if value := root.Get(path); value.Exists() && value.Type == gjson.False {
			return true
		}
	}
	for _, path := range []string{"code", "Code"} {
		if value := root.Get(path); value.Exists() && value.Type != gjson.Null && value.String() != "0" && value.String() != "200" {
			return true
		}
	}
	return false
}

func assetResponseHasError(value gjson.Result) bool {
	if !value.Exists() || value.Type == gjson.Null || value.Type == gjson.False {
		return false
	}
	if value.IsObject() {
		return len(value.Map()) > 0
	}
	if value.IsArray() {
		return len(value.Array()) > 0
	}
	if value.Type == gjson.Number {
		return value.Num != 0
	}
	return strings.TrimSpace(value.String()) != ""
}

func assetResponseStrings(body []byte, fields ...string) []string {
	var result []string
	for _, root := range []string{"", "Result.", "data.", "result."} {
		for _, field := range fields {
			if value := gjson.GetBytes(body, root+field); value.Type == gjson.String && value.String() != "" && !slices.Contains(result, value.String()) {
				result = append(result, value.String())
			}
		}
	}
	return result
}

func assetResultRecords(body []byte, bareIDFields ...string) []gjson.Result {
	root := gjson.ParseBytes(body)
	if result := root.Get("Result"); result.Exists() {
		return []gjson.Result{result}
	}
	// A resource can have a data extension with its own unrelated IDs.
	for _, field := range bareIDFields {
		if id := root.Get(field); id.Type == gjson.String && id.Str != "" {
			return []gjson.Result{root}
		}
	}
	var records []gjson.Result
	for _, field := range []string{"data", "result"} {
		if nested := root.Get(field); nested.IsObject() {
			records = append(records, nested)
		}
	}
	return append(records, root)
}

func assetObjectIDs(record gjson.Result, fields ...string) []string {
	var ids []string
	for _, field := range fields {
		if id := record.Get(field); id.Type == gjson.String && id.Str != "" && !slices.Contains(ids, id.Str) {
			ids = append(ids, id.Str)
		}
	}
	return ids
}

func assetRecordHandles(record gjson.Result) (assetID, upstreamID, taskID string, err error) {
	// Several suppliers use a distinct upstream_asset_id for the original
	// asset. The other ID spellings identify one resource in this record.
	record.ForEach(func(key, value gjson.Result) bool {
		var dest *string
		switch key.Str {
		case "Id", "id", "asset_id", "AssetId":
			dest = &assetID
		case "upstream_asset_id":
			dest = &upstreamID
		case "task_id", "TaskId":
			dest = &taskID
		default:
			return true
		}
		if value.Type == gjson.Null || value.Type == gjson.String && value.Str == "" {
			return true
		}
		if value.Type != gjson.String || (*dest != "" && *dest != value.Str) {
			err = model.ErrAssetNotOwned
			return false
		}
		*dest = value.Str
		return true
	})
	return
}

func assetResultHandles(body []byte) (gjson.Result, []string, []string, error) {
	records := assetResultRecords(body, "Id", "id", "asset_id", "AssetId")
	for _, candidate := range records {
		assetID, upstreamID, taskID, err := assetRecordHandles(candidate)
		if err != nil {
			return candidate, nil, nil, err
		}
		var ids, taskIDs []string
		if assetID != "" {
			ids = append(ids, assetID)
		}
		if upstreamID != "" && upstreamID != assetID {
			ids = append(ids, upstreamID)
		}
		if taskID != "" {
			taskIDs = []string{taskID}
		}
		if len(ids) != 0 || len(taskIDs) != 0 {
			return candidate, ids, taskIDs, nil
		}
	}
	return records[0], nil, nil, nil
}

func assetSessionResult(body []byte) (gjson.Result, []string) {
	fields := []string{"BytedToken", "bytedToken", "byted_token"}
	records := assetResultRecords(body, fields...)
	for _, candidate := range records {
		if tokens := assetObjectIDs(candidate, fields...); len(tokens) != 0 {
			return candidate, tokens
		}
	}
	return records[0], nil
}

// An ordinary REST envelope can echo a GroupId outside the created group.
// A liveness result instead identifies the new group by GroupId.
func assetGroupResult(body []byte, backend string, exchange bool) (gjson.Result, []string) {
	primary, fallback := []string{"Id", "id"}, assetGroupIDFields
	bareIDFields := primary
	if exchange {
		primary, fallback = fallback, primary
		bareIDFields = nil
	} else if backend == configurable.OfficialAssetBackend {
		fallback = nil
	}
	records := assetResultRecords(body, bareIDFields...)
	for _, fields := range [][]string{primary, fallback} {
		for _, record := range records {
			for _, field := range fields {
				id := record.Get(field)
				if id.Type != gjson.String || id.Str == "" {
					continue
				}
				if backend == "seedance-tgxmaas" {
					alias := record.Get("upstream_group_id")
					if alias.Type == gjson.String && alias.Str != "" && alias.Str != id.Str {
						return record, []string{id.Str, alias.Str}
					}
				}
				return record, []string{id.Str}
			}
		}
	}
	// Pending liveness checks can contain a status without a group ID.
	return records[0], nil
}

var assetGroupIDFields = []string{"GroupId", "group_id", "groupId"}

// Only fill missing ownership metadata. Conflicting provider metadata cannot
// move an existing handle to another project or parent group.
func assetResponseGroupIDs(binding *model.AssetBinding, record gjson.Result) ([]string, error) {
	project, err := assetRequestProject(nil, record)
	if err != nil || (project != "" && binding.Project != "" && project != binding.Project) {
		return nil, model.ErrAssetNotOwned
	}
	if project != "" {
		binding.Project = project
	}
	if binding.Kind != "asset" && binding.Kind != "task" {
		return nil, nil
	}
	var groups []string
	for _, field := range assetGroupIDFields {
		group := record.Get(field)
		if !group.Exists() || group.Type == gjson.Null || (group.Type == gjson.String && group.Str == "") {
			continue
		}
		if group.Type != gjson.String || !validAssetHandle(group.Str) {
			return nil, model.ErrAssetNotOwned
		}
		if !slices.Contains(groups, group.Str) {
			groups = append(groups, group.Str)
		}
	}
	return groups, nil
}

func applyAssetResponseMetadata(ctx context.Context, binding *model.AssetBinding, record gjson.Result, known ...model.AssetBinding) error {
	groups, err := assetResponseGroupIDs(binding, record)
	if err != nil {
		return err
	}
	return resolveAssetResponseGroups(ctx, binding, groups, known)
}

func resolveAssetResponseGroups(ctx context.Context, binding *model.AssetBinding, ids []string, known []model.AssetBinding) error {
	for _, id := range ids {
		var groups []model.AssetBinding
		for _, group := range known {
			if group.Kind == "group" && group.ID == id && group.Project != "" && group.ChannelID == binding.ChannelID && group.Scope == binding.Scope && group.UserID == binding.UserID {
				groups = []model.AssetBinding{group}
				break
			}
		}
		if len(groups) == 0 {
			var err error
			groups, err = model.FindScopedAssetBindingsContext(ctx, binding.ChannelID, binding.UserID, binding.Scope, "group", id)
			if err != nil {
				if errors.Is(err, model.ErrAssetRevoked) {
					return err
				}
				common.SysError("read response asset group binding: " + err.Error())
				return errAssetStateUnavailable
			}
		}
		for _, owned := range groups {
			if owned.ChannelID == binding.ChannelID && owned.Scope == binding.Scope {
				if owned.Project != "" && binding.Project != "" && owned.Project != binding.Project {
					return model.ErrAssetNotOwned
				}
				if binding.Project == "" {
					binding.Project = owned.Project
				}
				id = owned.CanonicalID
			}
		}
		if binding.GroupID != "" && binding.GroupID != id {
			return model.ErrAssetNotOwned
		}
		binding.GroupID = id
	}
	return nil
}

func rememberAssetResponse(c *gin.Context, resource *configurable.ResourceConfig, body []byte) error {
	if !resource.AssetLibrary {
		return nil
	}
	raw, ok := c.Get(assetAccessContextKey)
	if !ok {
		return fmt.Errorf("asset access policy was not initialized")
	}
	a := raw.(*assetAccessRequest)
	// REST delete endpoints may return 204 with no JSON body.
	if !assetResponseSuccessful(body) && !(a.op.action == "delete" && strings.TrimSpace(string(body)) == "") {
		return nil
	}
	if a.op.action == "delete" {
		return rememberAssetDeletion(a)
	}
	if a.op.action == "list" || a.op.action == "update" {
		return nil
	}
	kind := a.op.kind
	if a.op.action == "exchange" {
		kind = "group"
	}
	var ids, taskIDs []string
	record := gjson.ParseBytes(body)
	switch kind {
	case "session":
		record, ids = assetSessionResult(body)
	case "group":
		record, ids = assetGroupResult(body, a.profile.ID, a.op.action == "exchange")
		if a.op.action == "create" && len(ids) == 0 {
			return errors.New("asset group creation returned no group ID")
		}
	case "asset":
		var err error
		record, ids, taskIDs, err = assetResultHandles(body)
		if err != nil {
			return err
		}
	default:
		ids = assetResponseStrings(body, "Id", "id")
	}
	binding := model.AssetBinding{ChannelID: a.channel.Id, UserID: common.GetContextKeyInt(c, constant.ContextKeyUserId), Backend: a.profile.ID, Scope: a.scope, Kind: kind, Project: a.project}
	if kind != "group" {
		binding.GroupID = a.groupID
	}
	if configurable.IsYHProfile(a.profile.ID) {
		binding.GroupType = record.Get("GroupType").String()
	}
	if kind == "session" {
		binding.ExpiresAt = common.GetTimestamp() + 30*60
	}
	if len(ids) > 0 {
		binding.CanonicalID = ids[0]
	}
	ctx := context.Background()
	if a.op.action == "get" {
		ctx = c.Request.Context()
	}
	ctx, cancel := context.WithTimeout(ctx, model.AssetOperationTimeout)
	defer cancel()
	if a.op.action == "get" {
		var canonicalID string
		for _, existing := range a.bindings {
			if existing.Kind == kind || (kind == "asset" && existing.Kind == "task") {
				if canonicalID != "" && canonicalID != existing.CanonicalID {
					return model.ErrAssetNotOwned
				}
				canonicalID = existing.CanonicalID
				returnedIDs := ids
				if existing.Kind == "task" {
					returnedIDs = taskIDs
				}
				if len(returnedIDs) > 0 && !slices.Contains(returnedIDs, existing.ID) && !slices.Contains(returnedIDs, existing.CanonicalID) {
					aliases, err := model.FindScopedAssetBindingsBatchContext(ctx, existing.ChannelID, existing.UserID, existing.Scope, existing.Kind, returnedIDs)
					if err != nil {
						return err
					}
					if !slices.ContainsFunc(aliases, func(alias model.AssetBinding) bool {
						return alias.Kind == existing.Kind && alias.CanonicalID == existing.CanonicalID && alias.Backend == existing.Backend
					}) {
						return model.ErrAssetNotOwned
					}
				}
				binding.CanonicalID = existing.CanonicalID
				if existing.GroupID != "" || kind == "group" {
					binding.GroupID = existing.GroupID
				}
			}
		}
	}
	groups, err := assetResponseGroupIDs(&binding, record)
	if err != nil {
		return err
	}
	if a.op.action == "get" && len(a.bindings) == 1 && len(taskIDs) == 0 && (kind == "asset" || kind == "group") {
		known := a.bindings[0]
		sameID := len(ids) == 0 || (len(ids) == 1 && ids[0] == known.ID)
		sameParent := len(groups) == 0 || (len(groups) == 1 && groups[0] == known.GroupID)
		if known.Kind == kind && known.UserID == binding.UserID && known.ChannelID == binding.ChannelID &&
			known.Scope == binding.Scope && sameID && sameParent && binding.GroupID == known.GroupID &&
			binding.Project == known.Project && (binding.GroupType == "" || binding.GroupType == known.GroupType) {
			current, err := model.AssetPollBindingUnchanged(ctx, known, len(groups) != 0)
			if err != nil || current {
				return err
			}
		}
	}
	if err := resolveAssetResponseGroups(ctx, &binding, groups, a.bindings); err != nil {
		return err
	}
	var bindings []model.AssetBinding
	add := func(kind, id string) {
		item := binding
		item.Kind, item.ID = kind, id
		bindings = append(bindings, item)
	}
	for _, id := range ids {
		add(kind, id)
	}
	for _, id := range taskIDs {
		add("task", id)
	}
	if a.op.action == "get" {
		for _, existing := range a.bindings {
			if existing.Kind == kind || (kind == "asset" && existing.Kind == "task") {
				add(existing.Kind, existing.ID)
			}
		}
	}
	if a.creation != nil {
		return model.FinishAssetCreation(ctx, a.creation, bindings)
	}
	return model.SaveAssetBindingsContext(ctx, bindings)
}

func rememberAssetDeletion(a *assetAccessRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), model.AssetOperationTimeout)
	defer cancel()
	for _, binding := range a.bindings {
		if binding.Kind == a.op.kind {
			if err := model.InvalidateAssetBindingsContext(ctx, binding, a.op.kind == "group"); err != nil {
				return err
			}
		}
	}
	return nil
}

func respondAssetAccessError(c *gin.Context, err error) {
	if respondAssetLookupError(c, err) {
		return
	}
	switch {
	case errors.Is(err, model.ErrAssetNotOwned):
		assetAccessError(c, http.StatusNotFound, "asset_not_found", model.ErrAssetNotOwned)
	case errors.Is(err, errUnsupportedAssetOperation):
		assetAccessError(c, http.StatusNotImplemented, "unsupported_asset_operation", err)
	case errors.Is(err, errAssetStateUnavailable):
		assetAccessError(c, http.StatusInternalServerError, "asset_state_unavailable", errAssetStateUnavailable)
	default:
		assetAccessError(c, http.StatusBadRequest, "invalid_asset_request", err)
	}
}

func rememberAssetPreGroupContext(ctx context.Context, c *gin.Context, resource *configurable.ResourceConfig, preID string, result map[string]any) error {
	if !resource.AssetLibrary || preID != "asset_group" {
		return nil
	}
	raw, ok := c.Get(assetAccessContextKey)
	if !ok {
		return fmt.Errorf("asset access policy was not initialized")
	}
	a := raw.(*assetAccessRequest)
	id, _ := result["id"].(string)
	if id == "" {
		return fmt.Errorf("automatic asset group did not return an ID")
	}
	binding := model.AssetBinding{ChannelID: a.channel.Id, UserID: common.GetContextKeyInt(c, constant.ContextKeyUserId), Backend: a.profile.ID, Scope: a.scope, Kind: "group", ID: id, Project: a.project}
	if err := model.SaveAssetBindingsContext(ctx, []model.AssetBinding{binding}); err != nil {
		return err
	}
	a.groupID = id
	return nil
}
