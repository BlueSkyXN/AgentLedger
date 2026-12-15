package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

const (
	ReconcileInserted = "inserted"
	ReconcileUpdated  = "updated"
	ReconcileSkipped  = "skipped"
	ReconcileRejected = "rejected"
)

type ImportRun struct {
	ID             string `json:"id"`
	StartedAtMs    int64  `json:"started_at_ms"`
	FinishedAtMs   int64  `json:"finished_at_ms"`
	Status         string `json:"status"`
	FilesScanned   int    `json:"files_scanned"`
	EventsAdded    int    `json:"events_added"`
	EventsUpdated  int    `json:"events_updated"`
	EventsSkipped  int    `json:"events_skipped"`
	EventsRejected int    `json:"events_rejected"`
	Error          string `json:"error,omitempty"`
}

// RejectError describes an event-level incompatibility. It contains a stable
// code and deliberately omits source paths, session IDs, token values, and raw
// source content so it is safe to include in import warnings.
type RejectError struct {
	Code string `json:"code"`
}

func (e *RejectError) Error() string {
	return "event rejected: " + e.Code
}

func IsRejectError(err error) bool {
	var rejected *RejectError
	return errors.As(err, &rejected)
}

func reject(code string) error {
	return &RejectError{Code: code}
}

func (d *Database) StartImportRun(runID string) error {
	_, err := d.conn.Exec(`
        INSERT INTO import_runs (id, started_at_ms, status)
        VALUES (?, ?, 'running')
    `, runID, time.Now().UnixMilli())
	return err
}

func (d *Database) FinishImportRun(runID string, filesScanned, eventsAdded, eventsUpdated, eventsSkipped, eventsRejected int) error {
	return d.FinishImportRunWithStatus(runID, filesScanned, eventsAdded, eventsUpdated, eventsSkipped, eventsRejected, "completed", "")
}

func (d *Database) FinishImportRunWithStatus(runID string, filesScanned, eventsAdded, eventsUpdated, eventsSkipped, eventsRejected int, status, warningText string) error {
	if status == "" {
		status = "completed"
	}
	_, err := d.conn.Exec(`
        UPDATE import_runs SET
            finished_at_ms = ?, status = ?, files_scanned = ?,
            events_added = ?, events_updated = ?, events_skipped = ?, events_rejected = ?, error = ?
        WHERE id = ?
    `, time.Now().UnixMilli(), status, filesScanned, eventsAdded, eventsUpdated, eventsSkipped, eventsRejected, nullIfEmpty(warningText), runID)
	return err
}

// UpsertEvent applies the same deterministic reconcile contract used by merge.
// A rejected event is never written and returns status "rejected" plus a
// *RejectError so import can count it and continue the rest of the run.
func (d *Database) UpsertEvent(event *model.UsageEvent) (string, error) {
	return d.upsertEvent(event, nil, nil)
}

// UpsertEventReplacing atomically replaces source records proven to be covered by a summary.
func (d *Database) UpsertEventReplacing(event *model.UsageEvent, coveredIDs []string) (string, error) {
	return d.upsertEvent(event, coveredIDs, nil)
}

// UpsertClaudeResponse 兼容旧版只保留完整末块的情况。识别已有用量，不删除旧行。
func (d *Database) UpsertClaudeResponse(event *model.UsageEvent, blocks []*model.UsageEvent) (string, error) {
	return d.upsertEvent(event, nil, blocks)
}

func (d *Database) upsertEvent(event *model.UsageEvent, coveredIDs []string, blocks []*model.UsageEvent) (status string, err error) {
	incoming := canonicalParserEvent(normalizedEvent(event))
	if err := ValidateEvent(incoming); err != nil {
		return ReconcileRejected, err
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if err = migrateClaudeRequestlessEvent(tx, incoming); err != nil {
		return ReconcileRejected, err
	}
	existing, err := selectEvent(tx, incoming.EventID)
	if errors.Is(err, sql.ErrNoRows) {
		existing = nil
		err = nil
	}
	if err != nil {
		return "", err
	}
	if len(blocks) > 0 && (existing == nil || existing.AccountingProfile != incoming.AccountingProfile) {
		for _, block := range blocks {
			if existing != nil && existing.EventID != block.EventID {
				continue
			}
			alias, lookupErr := reviewedObservation(tx, block)
			if lookupErr != nil {
				return "", lookupErr
			}
			if alias != nil && claudeResponseAlias(incoming, block, alias) {
				_ = tx.Rollback()
				return ReconcileSkipped, nil
			}
		}
	}
	if isAntigravityEvent(incoming) {
		existing, err = selectAntigravityMatch(tx, incoming, existing)
		if err != nil {
			if IsRejectError(err) {
				return ReconcileRejected, err
			}
			return "", err
		}
	}
	if existing == nil {
		match, duplicate, semErr := selectSemanticMatch(tx, incoming)
		if semErr != nil {
			if IsRejectError(semErr) {
				return ReconcileRejected, semErr
			}
			return "", semErr
		}
		if duplicate {
			_ = tx.Rollback()
			return ReconcileSkipped, nil
		}
		if match != nil {
			existing, incoming = match, withCodexTier(match, incoming)
		}
	}

	canonical, status, decisionErr := reconcile(existing, incoming)
	if decisionErr != nil {
		_ = tx.Rollback()
		return ReconcileRejected, decisionErr
	}
	switch status {
	case ReconcileInserted:
		err = insertEvent(tx, canonical)
	case ReconcileUpdated:
		err = updateEvent(tx, canonical)
	case ReconcileSkipped:
		// Exact duplicates are intentionally zero-write.
	default:
		err = fmt.Errorf("unexpected reconcile status %q", status)
	}
	if err != nil {
		return "", err
	}
	for _, id := range coveredIDs {
		if incoming.SourceProduct != "copilot-session-state" || id == incoming.EventID {
			return ReconcileRejected, reject("invalid_source_replacement")
		}
		covered, lookupErr := selectEvent(tx, id)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			continue
		}
		if lookupErr != nil {
			return "", lookupErr
		}
		if covered.SourceProduct != "copilot-otel" || covered.Channel != "copilot" ||
			covered.SessionID == "" || covered.SessionID != incoming.SessionID ||
			covered.ModelNormalized != incoming.ModelNormalized || covered.TimestampMs > incoming.TimestampMs {
			return ReconcileRejected, reject("invalid_source_replacement")
		}
		if _, err = tx.Exec(`DELETE FROM usage_events WHERE event_id = ?`, id); err != nil {
			return "", err
		}
		if status == ReconcileSkipped {
			status = ReconcileUpdated
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return status, nil
}

// ValidateEvent enforces source-backed facts before SQLite constraints are hit.
// Accounting relationships are profile-specific because cache and reasoning
// buckets overlap differently across agent products.
func ValidateEvent(event *model.UsageEvent) error {
	if event == nil {
		return reject("nil_event")
	}
	if strings.TrimSpace(event.EventID) == "" || event.IdentityVersion != model.IdentityVersion ||
		strings.TrimSpace(event.IdentityStrategy) == "" || strings.TrimSpace(event.IdentityScope) == "" ||
		strings.TrimSpace(event.ContentSHA256) == "" {
		return reject("invalid_identity")
	}
	if !validIdentityStrategy(event.IdentityStrategy) {
		return reject("unsupported_identity_strategy")
	}
	if event.TimestampMs <= 0 {
		return reject("invalid_timestamp")
	}
	if strings.TrimSpace(event.SessionKey) == "" {
		return reject("missing_session")
	}
	if strings.TrimSpace(event.Channel) == "" || strings.TrimSpace(event.SourceProduct) == "" {
		return reject("missing_source")
	}
	if strings.TrimSpace(event.EventGranularity) == "" {
		return reject("missing_granularity")
	}
	for _, value := range []int64{
		event.InputTokens, event.OutputTokens, event.ReasoningTokens,
		event.CacheCreationTokens, event.CacheReadTokens, event.TotalTokens,
	} {
		if value < 0 {
			return reject("negative_token")
		}
	}
	if event.SourceTotalTokens != nil && *event.SourceTotalTokens < 0 {
		return reject("negative_source_total")
	}
	if event.RawInputTokens != nil && *event.RawInputTokens < 0 {
		return reject("negative_raw_input")
	}
	if event.CacheCreation1hTokens != nil && (*event.CacheCreation1hTokens < 0 || *event.CacheCreation1hTokens > event.CacheCreationTokens) {
		return reject("invalid_cache_ttl_split")
	}
	if event.TotalTokens < maxTokenBucket(event) {
		return reject("accounting_total_below_bucket")
	}
	if err := validateAccountingProfile(event); err != nil {
		return err
	}
	return nil
}

func validIdentityStrategy(value string) bool {
	switch value {
	case "native_event", "native_message", "native_request", "session_turn", "session_record", "content_fallback":
		return true
	default:
		return false
	}
}

func maxTokenBucket(event *model.UsageEvent) int64 {
	maximum := int64(0)
	for _, value := range []int64{event.InputTokens, event.OutputTokens, event.ReasoningTokens, event.CacheCreationTokens, event.CacheReadTokens} {
		if value > maximum {
			maximum = value
		}
	}
	return maximum
}

func validateAccountingProfile(event *model.UsageEvent) error {
	var expected int64
	strict := true
	switch event.TokenAccountingMethod {
	case model.AccClaudeUsageSum:
		expected = event.InputTokens + event.OutputTokens + event.ReasoningTokens + event.CacheCreationTokens + event.CacheReadTokens
	case model.AccCodexLastTokenUsage, model.AccCodexTotalDelta, model.AccCodexHeadlessUsage:
		expected = event.InputTokens + event.CacheCreationTokens + event.CacheReadTokens + max64(event.OutputTokens, event.ReasoningTokens)
		if expected > event.TotalTokens {
			return reject("accounting_total_mismatch")
		}
		if expected < event.TotalTokens && event.ObservabilityLevel != "partial" {
			return reject("accounting_total_mismatch")
		}
		strict = false
	case model.AccCursorAgentExec:
		expected = event.InputTokens + event.OutputTokens + event.CacheCreationTokens + event.CacheReadTokens
		if event.ReasoningTokens != 0 || event.RawInputTokens == nil || event.SourceTotalTokens == nil ||
			*event.RawInputTokens != event.InputTokens+event.CacheCreationTokens+event.CacheReadTokens ||
			*event.SourceTotalTokens != *event.RawInputTokens+event.OutputTokens ||
			*event.SourceTotalTokens != event.TotalTokens {
			return reject("accounting_total_mismatch")
		}
	case model.AccCopilotSessionMetrics:
		expected = event.InputTokens + event.OutputTokens + event.CacheCreationTokens + event.CacheReadTokens
		if event.AccountingProfile == model.CopilotSessionInclusiveProfile {
			if event.ReasoningTokens > event.OutputTokens || event.RawInputTokens == nil ||
				*event.RawInputTokens != event.InputTokens+event.CacheCreationTokens+event.CacheReadTokens {
				return reject("accounting_total_mismatch")
			}
		} else {
			expected += event.ReasoningTokens
		}
	case model.AccCopilotOtelParts:
		expected = event.InputTokens + event.OutputTokens + event.ReasoningTokens + event.CacheCreationTokens + event.CacheReadTokens
	case model.AccCopilotOtelTotalFallback:
		strict = false
	case model.AccGeminiUsage:
		expected = event.InputTokens + event.OutputTokens + event.ReasoningTokens + event.CacheCreationTokens + event.CacheReadTokens
	case model.AccWorkBuddyRawUsage:
		if event.ReasoningTokens > event.OutputTokens {
			return reject("accounting_reasoning_exceeds_output")
		}
		expected = event.InputTokens + event.OutputTokens + event.CacheCreationTokens + event.CacheReadTokens
	case model.AccAntigravityModelUsage:
		var valid bool
		expected, valid = model.AntigravityTotal(event.InputTokens, event.OutputTokens, event.ReasoningTokens, event.CacheCreationTokens, event.CacheReadTokens)
		if !valid {
			return reject("accounting_total_mismatch")
		}
		if err := validateAntigravityEvidence(event); err != nil {
			return err
		}
	case model.AccZCodeModelUsage:
		if event.ReasoningTokens > event.OutputTokens {
			return reject("accounting_reasoning_exceeds_output")
		}
		expected = event.InputTokens + event.OutputTokens + event.CacheCreationTokens + event.CacheReadTokens
		if event.RawInputTokens == nil || event.SourceTotalTokens == nil ||
			*event.RawInputTokens != event.InputTokens+event.CacheCreationTokens+event.CacheReadTokens ||
			*event.SourceTotalTokens != expected ||
			event.TotalTokens != expected {
			return reject("accounting_total_mismatch")
		}
	default:
		strict = false
	}
	if strict && event.TotalTokens != expected {
		return reject("accounting_total_mismatch")
	}
	return nil
}

func max64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}

func normalizedEvent(event *model.UsageEvent) *model.UsageEvent {
	if event == nil {
		return nil
	}
	copy := *event
	copy.EventID = strings.TrimSpace(copy.EventID)
	copy.IdentityStrategy = strings.TrimSpace(copy.IdentityStrategy)
	copy.IdentityScope = strings.TrimSpace(copy.IdentityScope)
	copy.ContentSHA256 = strings.TrimSpace(copy.ContentSHA256)
	copy.Channel = strings.TrimSpace(copy.Channel)
	copy.SourceProduct = strings.TrimSpace(copy.SourceProduct)
	copy.Provider = strings.TrimSpace(copy.Provider)
	copy.ModelRaw = strings.TrimSpace(copy.ModelRaw)
	modelNormalized := model.CanonicalModelID(copy.ModelNormalized)
	copy.ModelResolution = strings.TrimSpace(copy.ModelResolution)
	copy.SessionKey = strings.TrimSpace(copy.SessionKey)
	if copy.IdentityVersion == 0 {
		copy.IdentityVersion = model.IdentityVersion
	}
	if modelNormalized == "" {
		modelNormalized = "unknown"
	}
	if copy.ModelNormalized != modelNormalized {
		copy.ModelNormalized = modelNormalized
		if copy.ContentSHA256 != "" {
			if hash, err := contentSHA256ForEvent(&copy); err == nil {
				copy.ContentSHA256 = hash
			}
		}
	}
	if copy.ModelResolution == "" && strings.EqualFold(copy.ModelNormalized, "unknown") {
		copy.ModelResolution = model.ModelResolutionUnknown
		copy.ModelIsFallback = true
	}
	now := time.Now().UnixMilli()
	if copy.ImportedAtMs <= 0 {
		copy.ImportedAtMs = now
	}
	if copy.UpdatedAtMs <= 0 {
		copy.UpdatedAtMs = now
	}
	return &copy
}

func reconcile(existing, incoming *model.UsageEvent) (*model.UsageEvent, string, error) {
	original := existing
	existing = canonicalParserEvent(existing)
	incoming = canonicalParserEvent(incoming)
	upgraded := original != nil && (original.ParserVersion != existing.ParserVersion || original.ContentSHA256 != existing.ContentSHA256)
	if existing == nil {
		return incoming, ReconcileInserted, nil
	}
	if isAntigravityEvent(existing) && isAntigravityEvent(incoming) &&
		(existing.ParserVersion == model.AntigravityParser || incoming.ParserVersion == model.AntigravityParser) {
		return reconcileAntigravity(existing, incoming)
	}
	if existing.EventID != incoming.EventID || existing.IdentityVersion != incoming.IdentityVersion ||
		existing.IdentityStrategy != incoming.IdentityStrategy || existing.IdentityScope != incoming.IdentityScope {
		return nil, ReconcileRejected, reject("identity_conflict")
	}
	if existing.TimestampMs != incoming.TimestampMs {
		return nil, ReconcileRejected, reject("timestamp_conflict")
	}
	if existing.SessionKey != incoming.SessionKey || knownConflict(existing.SessionID, incoming.SessionID) ||
		(knownConflict(existing.SessionPathID, incoming.SessionPathID) && !sameCodexRollout(existing, incoming) && !sameNativeLog(existing, incoming)) {
		return nil, ReconcileRejected, reject("session_conflict")
	}
	if existing.Channel != incoming.Channel || existing.SourceProduct != incoming.SourceProduct {
		return nil, ReconcileRejected, reject("source_conflict")
	}
	if existing.EventGranularity != incoming.EventGranularity {
		return nil, ReconcileRejected, reject("granularity_conflict")
	}
	if claudeResponseGrowth(incoming, existing) {
		return existing, ReconcileSkipped, nil
	}
	if claudeResponseGrowth(existing, incoming) {
		projected := *existing
		projected.ParserVersion = incoming.ParserVersion
		projected.OutputTokens, projected.TotalTokens = incoming.OutputTokens, incoming.TotalTokens
		existing = &projected
		upgraded = true
	}
	if !sameTokenUsage(existing, incoming) || optionalIntConflict(existing.SourceTotalTokens, incoming.SourceTotalTokens) || optionalIntConflict(existing.RawInputTokens, incoming.RawInputTokens) || optionalIntConflict(existing.CacheCreation1hTokens, incoming.CacheCreation1hTokens) {
		return nil, ReconcileRejected, reject("token_conflict")
	}
	tierEnrichment := compatibleCodexTierProfiles(existing, incoming)
	originEnrichment := claudeProfileUpgrade(existing, incoming)
	if knownConflict(existing.TokenAccountingMethod, incoming.TokenAccountingMethod) || knownConflict(existing.AccountingProfile, incoming.AccountingProfile) && !tierEnrichment && !originEnrichment {
		return nil, ReconcileRejected, reject("accounting_conflict")
	}
	if knownConflict(existing.Provider, incoming.Provider) {
		return nil, ReconcileRejected, reject("provider_conflict")
	}

	existingModelRank := modelEvidenceRank(existing)
	incomingModelRank := modelEvidenceRank(incoming)
	existingCanon := model.CanonicalModelID(existing.ModelNormalized)
	incomingCanon := model.CanonicalModelID(incoming.ModelNormalized)
	if existingModelRank == 2 && incomingModelRank == 2 && !strings.EqualFold(existingCanon, incomingCanon) {
		return nil, ReconcileRejected, reject("direct_model_conflict")
	}
	canonical := *existing
	contentChanged := false
	metadataChanged := upgraded
	if incomingModelRank > existingModelRank {
		canonical.ModelRaw = incoming.ModelRaw
		canonical.ModelNormalized = incomingCanon
		canonical.ModelResolution = incoming.ModelResolution
		canonical.ModelIsFallback = incoming.ModelIsFallback
		contentChanged = true
	} else if incomingModelRank == existingModelRank && strings.EqualFold(existingCanon, incomingCanon) {
		if canonical.ModelNormalized != existingCanon {
			canonical.ModelNormalized = existingCanon
			contentChanged = true
		}
		contentChanged = fillString(&canonical.ModelRaw, incoming.ModelRaw) || contentChanged
		contentChanged = fillString(&canonical.ModelResolution, incoming.ModelResolution) || contentChanged
	}
	contentChanged = fillKnownString(&canonical.Provider, incoming.Provider) || contentChanged
	contentChanged = fillString(&canonical.TokenAccountingMethod, incoming.TokenAccountingMethod) || contentChanged
	if (originEnrichment && existing.AccountingProfile == claudeProfile) ||
		(tierEnrichment && model.ServiceTierFromAccountingProfile(existing.Channel, existing.AccountingProfile) == "") {
		canonical.AccountingProfile = incoming.AccountingProfile
		contentChanged = true
	}
	contentChanged = fillString(&canonical.AccountingProfile, incoming.AccountingProfile) || contentChanged
	contentChanged = fillOptionalInt(&canonical.SourceTotalTokens, incoming.SourceTotalTokens) || contentChanged
	contentChanged = fillOptionalInt(&canonical.RawInputTokens, incoming.RawInputTokens) || contentChanged
	// A TTL split learned from a newer parser fills an unknown (NULL) value;
	// a disagreeing known value is rejected above as token_conflict.
	contentChanged = fillOptionalInt(&canonical.CacheCreation1hTokens, incoming.CacheCreation1hTokens) || contentChanged
	contentChanged = fillString(&canonical.ObservabilityLevel, incoming.ObservabilityLevel) || contentChanged

	metadataChanged = fillString(&canonical.ParserVersion, incoming.ParserVersion) || metadataChanged
	metadataChanged = fillString(&canonical.SessionID, incoming.SessionID) || metadataChanged
	metadataChanged = fillString(&canonical.SessionPathID, incoming.SessionPathID) || metadataChanged
	metadataChanged = fillString(&canonical.TurnID, incoming.TurnID) || metadataChanged
	metadataChanged = fillString(&canonical.ProjectPath, incoming.ProjectPath) || metadataChanged
	metadataChanged = fillString(&canonical.MessageID, incoming.MessageID) || metadataChanged
	metadataChanged = fillString(&canonical.RequestID, incoming.RequestID) || metadataChanged
	metadataChanged = fillString(&canonical.SourceFile, incoming.SourceFile) || metadataChanged
	metadataChanged = fillString(&canonical.RawSHA256, incoming.RawSHA256) || metadataChanged
	if canonical.LineNumber == 0 && incoming.LineNumber > 0 {
		canonical.LineNumber = incoming.LineNumber
		metadataChanged = true
	}

	if !contentChanged && !metadataChanged {
		if existing.ContentSHA256 == incoming.ContentSHA256 {
			return existing, ReconcileSkipped, nil
		}
		// A weaker model observation cannot downgrade stronger direct evidence.
		if incomingModelRank < existingModelRank {
			return existing, ReconcileSkipped, nil
		}
		// An observation without the cache TTL split (older parser or a legacy
		// v3 database) is the same fact with less detail, not a conflict.
		if (originEnrichment && incoming.AccountingProfile == claudeProfile) ||
			(tierEnrichment && model.ServiceTierFromAccountingProfile(incoming.Channel, incoming.AccountingProfile) == "") {
			return existing, ReconcileSkipped, nil
		}
		if lacksOnlyKnownCacheTTLSplit(existing, incoming) {
			return existing, ReconcileSkipped, nil
		}
		return nil, ReconcileRejected, reject("content_conflict")
	}
	canonical.ImportedAtMs = existing.ImportedAtMs
	canonical.UpdatedAtMs = max64(incoming.UpdatedAtMs, time.Now().UnixMilli())
	contentSHA256, hashErr := contentSHA256ForEvent(&canonical)
	if hashErr != nil {
		return nil, ReconcileRejected, reject("invalid_content_hash")
	}
	canonical.ContentSHA256 = contentSHA256
	return &canonical, ReconcileUpdated, nil
}

func compatibleCodexTierProfiles(left, right *model.UsageEvent) bool {
	if left.Channel != "codex" || right.Channel != "codex" {
		return false
	}
	leftBase, _, _ := strings.Cut(left.AccountingProfile, ";service_tier=")
	rightBase, _, _ := strings.Cut(right.AccountingProfile, ";service_tier=")
	if leftBase != rightBase || leftBase != "ledger" && leftBase != "ccusage_compatible" {
		return false
	}
	leftTier := model.ServiceTierFromAccountingProfile(left.Channel, left.AccountingProfile)
	rightTier := model.ServiceTierFromAccountingProfile(right.Channel, right.AccountingProfile)
	return leftTier == "" && left.AccountingProfile == leftBase && rightTier != "" || rightTier == "" && right.AccountingProfile == rightBase && leftTier != ""
}

func modelEvidenceRank(event *model.UsageEvent) int {
	modelID := strings.TrimSpace(event.ModelNormalized)
	if modelID == "" || strings.EqualFold(modelID, "unknown") || event.ModelIsFallback || strings.EqualFold(event.ModelResolution, model.ModelResolutionUnknown) {
		return 0
	}
	if event.ModelResolution == model.ModelResolutionDirectEvent {
		return 2
	}
	return 1
}

func knownConflict(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" || strings.EqualFold(left, "unknown") || strings.EqualFold(right, "unknown") {
		return false
	}
	return !strings.EqualFold(left, right)
}

func lacksOnlyKnownCacheTTLSplit(existing, incoming *model.UsageEvent) bool {
	if incoming.CacheCreation1hTokens != nil || existing.CacheCreation1hTokens == nil {
		return false
	}
	enriched := *incoming
	enriched.CacheCreation1hTokens = existing.CacheCreation1hTokens
	hash, err := contentSHA256ForEvent(&enriched)
	return err == nil && hash == existing.ContentSHA256
}

func optionalIntConflict(left, right *int64) bool {
	return left != nil && right != nil && *left != *right
}

func sameTokenUsage(left, right *model.UsageEvent) bool {
	return left.InputTokens == right.InputTokens &&
		left.OutputTokens == right.OutputTokens &&
		left.ReasoningTokens == right.ReasoningTokens &&
		left.CacheCreationTokens == right.CacheCreationTokens &&
		left.CacheReadTokens == right.CacheReadTokens &&
		left.TotalTokens == right.TotalTokens
}

func fillString(target *string, candidate string) bool {
	if strings.TrimSpace(*target) != "" || strings.TrimSpace(candidate) == "" {
		return false
	}
	*target = candidate
	return true
}

func fillKnownString(target *string, candidate string) bool {
	if !strings.EqualFold(strings.TrimSpace(*target), "unknown") && strings.TrimSpace(*target) != "" {
		return false
	}
	if strings.TrimSpace(candidate) == "" || strings.EqualFold(strings.TrimSpace(candidate), "unknown") {
		return false
	}
	*target = candidate
	return true
}

func fillOptionalInt(target **int64, candidate *int64) bool {
	if *target != nil || candidate == nil {
		return false
	}
	value := *candidate
	*target = &value
	return true
}

// eventColumns selects every usage_events column in scanEvent order. A legacy
// v3 database has no cache_creation_1h_tokens column, so readers of such a
// database select NULL in its place (see eventColumnsFor).
const eventColumns = `
    event_id, identity_version, identity_strategy, identity_scope, content_sha256,
    COALESCE(parser_version, ''), event_granularity,
    channel, source_product, COALESCE(provider, ''),
    COALESCE(model_raw, ''), model_normalized, COALESCE(model_resolution, ''), model_is_fallback,
    timestamp_ms, session_key, COALESCE(session_id, ''), COALESCE(session_path_id, ''),
    COALESCE(turn_id, ''), COALESCE(project_path, ''), COALESCE(message_id, ''), COALESCE(request_id, ''),
    COALESCE(source_file, ''), COALESCE(line_number, 0), COALESCE(raw_sha256, ''),
    input_tokens, output_tokens, reasoning_tokens, cache_creation_tokens, cache_read_tokens, total_tokens,
    source_total_tokens, raw_input_tokens, COALESCE(token_accounting_method, ''),
    COALESCE(accounting_profile, ''), COALESCE(observability_level, ''), imported_at_ms, updated_at_ms,
    cache_creation_1h_tokens
`

func eventColumnsFor(hasCacheCreation1h bool) string {
	if hasCacheCreation1h {
		return eventColumns
	}
	return strings.Replace(eventColumns, "cache_creation_1h_tokens", "NULL AS cache_creation_1h_tokens", 1)
}

type eventScanner interface {
	Scan(dest ...any) error
}

func scanEvent(scanner eventScanner) (*model.UsageEvent, error) {
	event := &model.UsageEvent{}
	var fallback int
	var sourceTotal, rawInput, cacheCreation1h sql.NullInt64
	err := scanner.Scan(
		&event.EventID, &event.IdentityVersion, &event.IdentityStrategy, &event.IdentityScope, &event.ContentSHA256,
		&event.ParserVersion, &event.EventGranularity,
		&event.Channel, &event.SourceProduct, &event.Provider,
		&event.ModelRaw, &event.ModelNormalized, &event.ModelResolution, &fallback,
		&event.TimestampMs, &event.SessionKey, &event.SessionID, &event.SessionPathID,
		&event.TurnID, &event.ProjectPath, &event.MessageID, &event.RequestID,
		&event.SourceFile, &event.LineNumber, &event.RawSHA256,
		&event.InputTokens, &event.OutputTokens, &event.ReasoningTokens, &event.CacheCreationTokens, &event.CacheReadTokens, &event.TotalTokens,
		&sourceTotal, &rawInput, &event.TokenAccountingMethod,
		&event.AccountingProfile, &event.ObservabilityLevel, &event.ImportedAtMs, &event.UpdatedAtMs,
		&cacheCreation1h,
	)
	if err != nil {
		return nil, err
	}
	event.ModelIsFallback = fallback != 0
	event.SourceTotalTokens = nullInt64Ptr(sourceTotal)
	event.RawInputTokens = nullInt64Ptr(rawInput)
	event.CacheCreation1hTokens = nullInt64Ptr(cacheCreation1h)
	return event, nil
}

func selectEvent(queryer interface {
	QueryRow(query string, args ...any) *sql.Row
}, eventID string) (*model.UsageEvent, error) {
	return scanEvent(queryer.QueryRow(`SELECT `+eventColumns+` FROM usage_events WHERE event_id = ?`, eventID))
}

func selectSemanticMatch(queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, event *model.UsageEvent) (*model.UsageEvent, bool, error) {
	key, keyed := semanticLookupKey(event)
	if !keyed && (event.Channel != "claude" || event.MessageID == "" || !isCanonicalSHA256(event.RawSHA256)) {
		return nil, false, nil
	}
	// 归档会改变路径派生的 session_key。用通道和来源时间索引定位，再校验完整会话和用量事实。
	query := `SELECT ` + eventColumns + ` FROM usage_events WHERE channel = ? AND timestamp_ms = ?`
	lookupID := event.SessionID
	if event.Channel == "claude" {
		lookupID = event.MessageID
		query += ` AND message_id = ?`
	} else {
		query += ` AND COALESCE(session_id, '') = ?`
	}
	rows, err := queryer.Query(query, event.Channel, event.TimestampMs, lookupID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var candidates []*model.UsageEvent
	for rows.Next() {
		candidate, err := scanEvent(rows)
		if err != nil {
			return nil, false, err
		}
		if claudePathAlias(candidate, event) {
			return nil, true, nil
		}
		if candidateKey, ok := semanticLookupKey(candidate); keyed && ok && candidateKey == key {
			candidates = append(candidates, candidate)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return matchSemantic(event, candidates)
}

func listEvents(queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, hasCacheCreation1h bool) ([]*model.UsageEvent, error) {
	rows, err := queryer.Query(`SELECT ` + eventColumnsFor(hasCacheCreation1h) + ` FROM usage_events ORDER BY event_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]*model.UsageEvent, 0)
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// RepairCanonicalModelIDs rewrites stored model_normalized values that still
// include a recognized trailing annotation and recomputes their content hashes.
func (d *Database) RepairCanonicalModelIDs() (updated int, err error) {
	rows, err := d.conn.Query(`
		SELECT event_id
		FROM usage_events
		WHERE instr(model_normalized, '(') > 0
		   OR instr(model_normalized, ')') > 0
		   OR lower(substr(rtrim(model_normalized, ' ' || char(9)), -4)) = '[1m]'
	`)
	if err != nil {
		return 0, err
	}
	var eventIDs []string
	for rows.Next() {
		var eventID string
		if err := rows.Scan(&eventID); err != nil {
			_ = rows.Close()
			return updated, err
		}
		eventIDs = append(eventIDs, eventID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return updated, err
	}
	if err := rows.Close(); err != nil {
		return updated, err
	}
	for _, eventID := range eventIDs {
		existing, selectErr := selectEvent(d.conn, eventID)
		if selectErr != nil {
			return updated, selectErr
		}
		status, upsertErr := d.UpsertEvent(existing)
		if upsertErr != nil {
			return updated, upsertErr
		}
		if status == ReconcileUpdated {
			updated++
		}
	}
	return updated, nil
}

func insertEvent(exec interface {
	Exec(query string, args ...any) (sql.Result, error)
}, event *model.UsageEvent) error {
	_, err := exec.Exec(`
        INSERT INTO usage_events (
            event_id, identity_version, identity_strategy, identity_scope, content_sha256,
            parser_version, event_granularity, channel, source_product, provider,
            model_raw, model_normalized, model_resolution, model_is_fallback,
            timestamp_ms, session_key, session_id, session_path_id, turn_id, project_path,
            message_id, request_id, source_file, line_number, raw_sha256,
            input_tokens, output_tokens, reasoning_tokens, cache_creation_tokens, cache_read_tokens, total_tokens,
            source_total_tokens, raw_input_tokens, token_accounting_method, accounting_profile, observability_level,
            imported_at_ms, updated_at_ms, cache_creation_1h_tokens
        ) VALUES (`+placeholders(39)+`)
    `, eventArgs(event)...)
	return err
}

func updateEvent(exec interface {
	Exec(query string, args ...any) (sql.Result, error)
}, event *model.UsageEvent) error {
	args := eventArgs(event)
	args = append(args[1:], event.EventID)
	_, err := exec.Exec(`
        UPDATE usage_events SET
            identity_version=?, identity_strategy=?, identity_scope=?, content_sha256=?,
            parser_version=?, event_granularity=?, channel=?, source_product=?, provider=?,
            model_raw=?, model_normalized=?, model_resolution=?, model_is_fallback=?,
            timestamp_ms=?, session_key=?, session_id=?, session_path_id=?, turn_id=?, project_path=?,
            message_id=?, request_id=?, source_file=?, line_number=?, raw_sha256=?,
            input_tokens=?, output_tokens=?, reasoning_tokens=?, cache_creation_tokens=?, cache_read_tokens=?, total_tokens=?,
            source_total_tokens=?, raw_input_tokens=?, token_accounting_method=?, accounting_profile=?, observability_level=?,
            imported_at_ms=?, updated_at_ms=?, cache_creation_1h_tokens=?
        WHERE event_id=?
    `, args...)
	return err
}

func eventArgs(event *model.UsageEvent) []any {
	return []any{
		event.EventID, event.IdentityVersion, event.IdentityStrategy, event.IdentityScope, event.ContentSHA256,
		nullIfEmpty(event.ParserVersion), event.EventGranularity, event.Channel, event.SourceProduct, nullIfEmpty(event.Provider),
		nullIfEmpty(event.ModelRaw), event.ModelNormalized, nullIfEmpty(event.ModelResolution), boolToInt(event.ModelIsFallback),
		event.TimestampMs, event.SessionKey, nullIfEmpty(event.SessionID), nullIfEmpty(event.SessionPathID), nullIfEmpty(event.TurnID), nullIfEmpty(event.ProjectPath),
		nullIfEmpty(event.MessageID), nullIfEmpty(event.RequestID), nullIfEmpty(event.SourceFile), nullableLine(event.LineNumber), nullIfEmpty(event.RawSHA256),
		event.InputTokens, event.OutputTokens, event.ReasoningTokens, event.CacheCreationTokens, event.CacheReadTokens, event.TotalTokens,
		nullableInt64(event.SourceTotalTokens), nullableInt64(event.RawInputTokens), nullIfEmpty(event.TokenAccountingMethod), nullIfEmpty(event.AccountingProfile), nullIfEmpty(event.ObservabilityLevel),
		event.ImportedAtMs, event.UpdatedAtMs, nullableInt64(event.CacheCreation1hTokens),
	}
}

func placeholders(count int) string {
	items := make([]string, count)
	for index := range items {
		items[index] = "?"
	}
	return strings.Join(items, ",")
}

type MergeConflict struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

type MergeResult struct {
	Added     int             `json:"inserted"`
	Updated   int             `json:"updated"`
	Skipped   int             `json:"skipped"`
	Rejected  int             `json:"rejected"`
	Conflicts []MergeConflict `json:"conflicts,omitempty"`
}

type MergeConflictError struct {
	Conflicts []MergeConflict
}

func (e *MergeConflictError) Error() string {
	return fmt.Sprintf("merge preflight rejected %d incompatible events", conflictTotal(e.Conflicts))
}

func conflictTotal(conflicts []MergeConflict) int {
	total := 0
	for _, conflict := range conflicts {
		total += conflict.Count
	}
	return total
}

type mergeAction struct {
	status string
	event  *model.UsageEvent
}

// MergeFrom accepts identity-v2 databases with schema v4 or legacy v3; a v3
// source contributes events whose cache TTL split is unknown. It performs the complete
// reconcile preflight before its first destination write; any conflict rolls
// back the transaction and leaves destination events unchanged.
func (d *Database) MergeFrom(incomingPath string) (result MergeResult, err error) {
	destinationAbs, err := filepath.Abs(d.path)
	if err != nil {
		return result, err
	}
	incomingAbs, err := filepath.Abs(incomingPath)
	if err != nil {
		return result, err
	}
	if destinationAbs == incomingAbs {
		return result, fmt.Errorf("cannot merge database into itself")
	}

	incomingDB, err := OpenReadOnlyV3(incomingPath)
	if err != nil {
		return result, fmt.Errorf("incoming database is not AgentLedger v3 identity v2: %w", err)
	}
	defer incomingDB.Close()
	incomingEvents, err := listEvents(incomingDB.conn, incomingDB.hasCacheCreation1hColumn())
	if err != nil {
		return result, err
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	existingEvents, err := listEvents(tx, true)
	if err != nil {
		return result, err
	}
	virtual := make(map[string]*model.UsageEvent, len(existingEvents)+len(incomingEvents))
	type identityUpgrade struct{ oldID, newID string }
	var identityUpgrades []identityUpgrade
	semanticIndex := make(semanticEventIndex)
	antigravityIndex := make(antigravityMergeIndex)
	for _, event := range existingEvents {
		if validationErr := validateStoredEvent(event); validationErr != nil {
			return result, fmt.Errorf("destination database contains an invalid event: %w", validationErr)
		}
		canonical := canonicalParserEvent(event)
		if canonical.EventID != event.EventID {
			identityUpgrades = append(identityUpgrades, identityUpgrade{event.EventID, canonical.EventID})
			copy := *event
			copy.EventID = canonical.EventID
			event = &copy
		}
		if _, exists := virtual[event.EventID]; exists {
			return result, reject("legacy_identity_collision")
		}
		virtual[event.EventID] = event
		semanticIndex.add(event)
		antigravityIndex.add(event)
	}
	actions := make([]mergeAction, 0, len(incomingEvents))
	conflictCounts := make(map[string]int)
	for _, sourceEvent := range incomingEvents {
		incoming := normalizedEvent(sourceEvent)
		if validationErr := ValidateEvent(incoming); validationErr != nil {
			var rejected *RejectError
			if errors.As(validationErr, &rejected) {
				conflictCounts[rejected.Code]++
			} else {
				conflictCounts["invalid_event"]++
			}
			continue
		}
		if validationErr := validateStoredEvent(incoming); validationErr != nil {
			var rejected *RejectError
			if errors.As(validationErr, &rejected) {
				conflictCounts[rejected.Code]++
			} else {
				conflictCounts["invalid_event"]++
			}
			continue
		}
		incoming = canonicalParserEvent(incoming)
		existing := virtual[incoming.EventID]
		if isAntigravityEvent(incoming) {
			matched, matchErr := antigravityIndex.match(virtual, incoming, existing)
			if matchErr != nil {
				conflictCounts["antigravity_identity_ambiguous"]++
				continue
			}
			existing = matched
		}
		if existing == nil {
			match, duplicate, matchErr := semanticIndex.match(incoming)
			if matchErr != nil {
				conflictCounts["codex_tier_ambiguous"]++
				continue
			}
			if duplicate {
				actions = append(actions, mergeAction{status: ReconcileSkipped})
				continue
			}
			if match != nil {
				existing, incoming = match, withCodexTier(match, incoming)
			}
		}
		canonical, status, decisionErr := reconcile(existing, incoming)
		if decisionErr != nil {
			var rejected *RejectError
			if errors.As(decisionErr, &rejected) {
				conflictCounts[rejected.Code]++
			} else {
				conflictCounts["reconcile_error"]++
			}
			continue
		}
		actions = append(actions, mergeAction{status: status, event: canonical})
		semanticIndex.remove(existing)
		antigravityIndex.remove(existing)
		virtual[canonical.EventID] = canonical
		semanticIndex.add(canonical)
		antigravityIndex.add(canonical)
	}
	if len(conflictCounts) > 0 {
		result.Conflicts = sortedConflicts(conflictCounts)
		result.Rejected = conflictTotal(result.Conflicts)
		_ = tx.Rollback()
		return result, &MergeConflictError{Conflicts: result.Conflicts}
	}

	for _, upgrade := range identityUpgrades {
		if _, err = tx.Exec(`UPDATE usage_events SET event_id = ?, parser_version = 'claude-v2' WHERE event_id = ?`, upgrade.newID, upgrade.oldID); err != nil {
			return result, err
		}
	}
	for _, action := range actions {
		switch action.status {
		case ReconcileInserted:
			if err = insertEvent(tx, action.event); err != nil {
				return result, err
			}
			result.Added++
		case ReconcileUpdated:
			if err = updateEvent(tx, action.event); err != nil {
				return result, err
			}
			result.Updated++
		case ReconcileSkipped:
			result.Skipped++
		}
	}
	if err = tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func validateStoredEvent(event *model.UsageEvent) error {
	if !isCanonicalSHA256(event.EventID) || !isCanonicalSHA256(event.SessionKey) {
		return reject("invalid_identity")
	}
	expected, err := contentSHA256ForEvent(event)
	if err != nil || expected != event.ContentSHA256 {
		return reject("invalid_content_hash")
	}
	return nil
}

func isCanonicalSHA256(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func sortedConflicts(counts map[string]int) []MergeConflict {
	keys := make([]string, 0, len(counts))
	for code := range counts {
		keys = append(keys, code)
	}
	slicesSort(keys)
	conflicts := make([]MergeConflict, 0, len(keys))
	for _, code := range keys {
		conflicts = append(conflicts, MergeConflict{Code: code, Count: counts[code]})
	}
	return conflicts
}

func slicesSort(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func (d *Database) GetStats() (map[string]interface{}, error) {
	stats := map[string]interface{}{
		"schema_version":   firstNonEmptyString(d.schemaVer, SchemaVersion),
		"identity_version": IdentityVersion,
	}
	queries := []struct {
		key   string
		query string
	}{
		{"total_events", `SELECT COUNT(*) FROM usage_events`},
		{"total_sessions", `SELECT COUNT(DISTINCT session_key) FROM usage_events`},
		{"total_import_runs", `SELECT COUNT(*) FROM import_runs`},
		{"total_tokens", `SELECT COALESCE(SUM(total_tokens), 0) FROM usage_events`},
	}
	for _, item := range queries {
		var value int64
		if err := d.conn.QueryRow(item.query).Scan(&value); err != nil {
			return nil, err
		}
		stats[item.key] = value
	}
	return stats, nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func nullIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableLine(value int) any {
	if value <= 0 {
		return nil
	}
	return value
}

func nullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	copy := value.Int64
	return &copy
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
