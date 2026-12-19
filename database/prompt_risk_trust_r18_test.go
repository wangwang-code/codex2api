package database

import (
	"context"
	"testing"
	"time"
)

func TestRecordPromptRiskTrustR18IgnoredPersistsEventAndCounters(t *testing.T) {
	db := newPromptPolicySQLiteTestDB(t)
	ctx := context.Background()
	policy, err := db.UpsertPromptRiskTrustPolicy(ctx, PromptRiskTrustPolicyInput{
		SubjectType: PromptRiskSubjectAPIKey, SubjectKey: "901", Source: PromptRiskTrustSourceAutomatic,
		Reason: "trusted translation user", RiskThreshold: 35,
		ValidUntil: time.Now().UTC().Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("UpsertPromptRiskTrustPolicy: %v", err)
	}
	if err := db.RecordPromptRiskTrustR18Ignored(ctx, policy.ID, policy.SubjectType, policy.SubjectKey, "request-hash-r18"); err != nil {
		t.Fatalf("RecordPromptRiskTrustR18Ignored: %v", err)
	}
	updated, err := db.GetPromptRiskTrustPolicy(ctx, policy.SubjectType, policy.SubjectKey)
	if err != nil {
		t.Fatalf("GetPromptRiskTrustPolicy: %v", err)
	}
	if updated.ModelReviewCount != 1 || updated.LastModelReviewAt == nil || updated.BypassCount != 1 || updated.LastBypassAt == nil {
		t.Fatalf("ignored R18 counters not persisted: %+v", updated)
	}
	events, err := db.ListPromptRiskTrustEvents(ctx, policy.SubjectType, policy.SubjectKey, 10)
	if err != nil || len(events) == 0 || events[0].EventType != PromptRiskTrustEventR18Ignored || events[0].RequestIDHash != "request-hash-r18" {
		t.Fatalf("ignored R18 event not persisted: events=%+v err=%v", events, err)
	}
}
