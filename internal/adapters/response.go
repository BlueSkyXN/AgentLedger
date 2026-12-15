package adapters

import (
	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
)

// UsageRevision 只描述可从现存源记录重建的旧、新投影。删除副本时必须
// 同时提供保留项，扫描和预览不持久化原始内容。
type UsageRevision struct {
	Before, After, Witness *fingerprint.ParsedRecord
	Kind                   string
}

type usageReview struct {
	collect   bool
	revisions []UsageRevision
}

func (r *usageReview) EnableUsageReview() { r.collect = true }
func (r *usageReview) TakeUsageRevisions() []UsageRevision {
	changes := r.revisions
	r.revisions = nil
	return changes
}
func reviewRecord(p *fingerprint.ParsedRecord) *fingerprint.ParsedRecord {
	if p == nil {
		return nil
	}
	copy := *p
	copy.FingerprintJSON = ""
	copy.SupersededRecords = nil
	copy.ResponseBlocks = nil
	return &copy
}
func (r *usageReview) add(kind string, before, after, witness *fingerprint.ParsedRecord) {
	if r.collect {
		r.revisions = append(r.revisions, UsageRevision{Before: reviewRecord(before), After: reviewRecord(after), Witness: reviewRecord(witness), Kind: kind})
	}
}
