package ecs

import (
	"context"
	"strings"
	"testing"
)

func TestPollResponseBodyAcceptsExactPageLimit(t *testing.T) {
	ctx := WithPollBudget(context.Background())
	body, err := readPollResponseBody(ctx, strings.NewReader(strings.Repeat("x", int(maxECSPageBodyBytes))))
	if err != nil {
		t.Fatalf("exact page limit rejected: %v", err)
	}
	if int64(len(body)) != maxECSPageBodyBytes {
		t.Fatalf("body length = %d, want %d", len(body), maxECSPageBodyBytes)
	}
}

func TestPollResponseBodyRejectsLimitPlusOne(t *testing.T) {
	ctx := WithPollBudget(context.Background())
	_, err := readPollResponseBody(ctx, strings.NewReader(strings.Repeat("x", int(maxECSPageBodyBytes)+1)))
	if err == nil || !strings.Contains(err.Error(), "page limit") {
		t.Fatalf("limit-plus-one error = %v, want page limit rejection", err)
	}
}

func TestPollResponseBodyEnforcesAggregateLimit(t *testing.T) {
	ctx := WithPollBudget(context.Background())
	page := strings.Repeat("x", int(maxECSPageBodyBytes))
	for i := int64(0); i < maxECSPollBodyBytes/maxECSPageBodyBytes; i++ {
		if _, err := readPollResponseBody(ctx, strings.NewReader(page)); err != nil {
			t.Fatalf("page %d within aggregate limit rejected: %v", i+1, err)
		}
	}
	if _, err := readPollResponseBody(ctx, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "poll response bytes") {
		t.Fatalf("aggregate overflow error = %v, want poll response byte rejection", err)
	}
}

func TestPollBudgetEnforcesAggregateRows(t *testing.T) {
	ctx := WithPollBudget(context.Background())
	if err := consumePollRows(ctx, maxECSPollRows); err != nil {
		t.Fatalf("rows at aggregate limit rejected: %v", err)
	}
	if err := consumePollRows(ctx, 1); err == nil || !strings.Contains(err.Error(), "decoded rows") {
		t.Fatalf("row overflow error = %v, want decoded row rejection", err)
	}
}

func TestPaginationMarkerLimit(t *testing.T) {
	if err := validatePaginationMarker(strings.Repeat("m", maxPaginationMarkerBytes)); err != nil {
		t.Fatalf("marker at limit rejected: %v", err)
	}
	if err := validatePaginationMarker(strings.Repeat("m", maxPaginationMarkerBytes+1)); err == nil {
		t.Fatal("marker over limit accepted")
	}
}

func TestBillingParsersRejectPageRowOverflow(t *testing.T) {
	jsonBody := `{"namespace":"ns","total_size":0,"total_size_unit":"KB","bucket_billing_info":[` +
		strings.Repeat(`{},`, maxECSBucketsPerList) + `{}` + `]}`
	xmlBody := `<namespace_billing_info><namespace>ns</namespace><total_size>0</total_size><total_size_unit>KB</total_size_unit>` +
		strings.Repeat(`<bucket_billing_info/>`, maxECSBucketsPerList+1) + `</namespace_billing_info>`
	for name, tc := range map[string]struct {
		body        string
		contentType string
	}{
		"json": {body: jsonBody, contentType: "application/json"},
		"xml":  {body: xmlBody, contentType: "application/xml"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseBilling([]byte(tc.body), tc.contentType); err == nil || !strings.Contains(err.Error(), "row limit") {
				t.Fatalf("billing parser error = %v, want row limit rejection", err)
			}
		})
	}
}

func TestInventoryParsersRejectPageRowOverflow(t *testing.T) {
	jsonBody := `{"object_bucket":[` + strings.Repeat(`{},`, maxECSBucketsPerList) + `{}` + `]}`
	xmlBody := `<object_buckets>` + strings.Repeat(`<object_bucket/>`, maxECSBucketsPerList+1) + `</object_buckets>`
	for name, tc := range map[string]struct {
		body        string
		contentType string
	}{
		"json": {body: jsonBody, contentType: "application/json"},
		"xml":  {body: xmlBody, contentType: "application/xml"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := ParseBucketList([]byte(tc.body), tc.contentType); err == nil || !strings.Contains(err.Error(), "row limit") {
				t.Fatalf("inventory parser error = %v, want row limit rejection", err)
			}
		})
	}
}
