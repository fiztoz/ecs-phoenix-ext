package ecs

import (
	"os"
	"strings"
	"testing"
)

func TestParseBillingRequiredTotalSize(t *testing.T) {
	jsonFixture, err := os.ReadFile("testdata/namespace_info.json")
	if err != nil {
		t.Fatal(err)
	}
	xmlFixture, err := os.ReadFile("testdata/namespace_info.xml")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name            string
		body            string
		contentType     string
		wantErr         string // substring of expected error; empty means success
		wantBytes       int64  // namespace bytes on success
		wantBucketBytes int64  // first bucket used bytes on success
	}{
		{
			name:        "json namespace missing total_size",
			body:        `{"name":"ns","namespace":"ns","total_size_unit":"GB","total_objects":0}`,
			contentType: "application/json",
			wantErr:     "ecs: namespace billing missing total_size",
		},
		{
			name:        "json bucket missing total_size",
			body:        `{"name":"ns","namespace":"ns","total_size":11,"total_size_unit":"GB","bucket_billing_info":[{"name":"bkt","total_size_unit":"GB"}]}`,
			contentType: "application/json",
			wantErr:     `ecs: bucket "bkt": missing total_size`,
		},
		{
			name:        "xml namespace missing total_size",
			body:        `<namespace_billing_info><name>ns</name><namespace>ns</namespace><total_size_unit>GB</total_size_unit></namespace_billing_info>`,
			contentType: "application/xml",
			wantErr:     "ecs: namespace billing missing total_size",
		},
		{
			name:        "xml namespace whitespace total_size",
			body:        `<namespace_billing_info><name>ns</name><namespace>ns</namespace><total_size>  </total_size><total_size_unit>GB</total_size_unit></namespace_billing_info>`,
			contentType: "application/xml",
			wantErr:     "ecs: namespace billing missing total_size",
		},
		{
			name:        "xml bucket missing total_size",
			body:        `<namespace_billing_info><name>ns</name><namespace>ns</namespace><total_size>11</total_size><total_size_unit>GB</total_size_unit><bucket_billing_info><name>bkt</name><total_size_unit>GB</total_size_unit></bucket_billing_info></namespace_billing_info>`,
			contentType: "application/xml",
			wantErr:     `ecs: bucket "bkt": missing total_size`,
		},
		{
			name:            "json explicit zero total_size",
			body:            `{"name":"ns","namespace":"ns","total_size":0,"total_size_unit":"GB","bucket_billing_info":[{"name":"bkt","total_size":0,"total_size_unit":"GB"}]}`,
			contentType:     "application/json",
			wantBytes:       0,
			wantBucketBytes: 0,
		},
		{
			name:            "xml explicit zero total_size",
			body:            `<namespace_billing_info><name>ns</name><namespace>ns</namespace><total_size>0</total_size><total_size_unit>GB</total_size_unit><bucket_billing_info><name>bkt</name><total_size>0</total_size><total_size_unit>GB</total_size_unit></bucket_billing_info></namespace_billing_info>`,
			contentType:     "application/xml",
			wantBytes:       0,
			wantBucketBytes: 0,
		},
		{
			name:            "json bucket optional mpu absent",
			body:            `{"name":"ns","namespace":"ns","total_size":1,"total_size_unit":"GB","bucket_billing_info":[{"name":"bkt","total_size":1,"total_size_unit":"GB"}]}`,
			contentType:     "application/json",
			wantBytes:       1073741824,
			wantBucketBytes: 1073741824,
		},
		{
			name:            "json complete fixture",
			body:            string(jsonFixture),
			contentType:     "application/json",
			wantBytes:       11811160064, // 11 GB, locked example from units_test.go
			wantBucketBytes: 11811160064,
		},
		{
			name:            "xml complete fixture",
			body:            string(xmlFixture),
			contentType:     "application/xml",
			wantBytes:       11811160064,
			wantBucketBytes: 11811160064,
		},
	}
	for _, c := range cases {
		got, err := ParseBilling([]byte(c.body), c.contentType)
		if c.wantErr != "" {
			if err == nil {
				t.Errorf("%s: expected error containing %q, got success", c.name, c.wantErr)
			} else if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: error %q does not contain %q", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
			continue
		}
		if got.NamespaceBytes != c.wantBytes {
			t.Errorf("%s: NamespaceBytes = %d, want %d", c.name, got.NamespaceBytes, c.wantBytes)
		}
		if len(got.Buckets) != 1 {
			t.Errorf("%s: len(Buckets) = %d, want 1", c.name, len(got.Buckets))
			continue
		}
		if got.Buckets[0].UsedBytes != c.wantBucketBytes {
			t.Errorf("%s: Buckets[0].UsedBytes = %d, want %d", c.name, got.Buckets[0].UsedBytes, c.wantBucketBytes)
		}
	}
}
