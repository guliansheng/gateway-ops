package relay

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Keep the pre-decode canonical allowlists in lockstep with the actual structs:
// a newly added JSON-tagged field must not bypass folded-alias checks.
func TestAssociationSensitiveFieldsMatchJSONStructTags(t *testing.T) {
	cases := []struct {
		value  any
		fields []string
	}{
		{UserAssociationEvidence{}, associationRootFields},
		{RegistrationIPEvidence{}, associationRegistrationFields},
		{AssociationEvidenceSource{}, associationSourceFields},
		{UserRiskReason{}, associationReasonFields},
	}
	for _, tc := range cases {
		typeOf := reflect.TypeOf(tc.value)
		want := make(map[string]bool)
		for i := 0; i < typeOf.NumField(); i++ {
			field := typeOf.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if field.IsExported() && name != "-" {
				if name == "" {
					name = field.Name
				}
				want[name] = true
			}
		}
		got := make(map[string]bool)
		for _, field := range tc.fields {
			if got[field] {
				t.Fatalf("%s duplicate field %q in validation allowlist", typeOf.Name(), field)
			}
			got[field] = true
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s validation fields %v differ from JSON fields %v", typeOf.Name(), got, want)
		}
	}
}

// JSON keys are checked after unescaping and before encoding/json's struct
// decoder can overwrite duplicate keys or match case-folded field aliases.
func TestUserAssociationEvidenceAmbiguousJSONFailsClosed(t *testing.T) {
	const good = `{"version":1,"status":"complete","registration":{"ip":"203.0.113.20","audit_log_ids":[7],"match_method":"registration_audit_email_exact"},"sources":[{"kind":"registration_audit","status":"confirmed","reference_ids":[7]}]}`
	cases := []struct {
		name, raw string
		want      string
	}{
		{"valid", good, "complete"},
		{"escaped canonical singleton", strings.Replace(good, `"status":"complete"`, `"\u0073tatus":"complete"`, 1), "complete"},
		{"unknown field ignored", strings.Replace(good, `"version":1`, `"other":{"status":"x","status":"y"},"version":1`, 1), "complete"},
		{"root duplicate", strings.Replace(good, `"status":"complete"`, `"status":"none","status":"complete"`, 1), "unavailable"},
		{"root alias", strings.Replace(good, `"status":"complete"`, `"status":"none","STATUS":"complete"`, 1), "unavailable"},
		{"root alias only", strings.Replace(good, `"status":"complete"`, `"Status":"complete"`, 1), "unavailable"},
		{"root unicode fold", strings.Replace(good, `"status":"complete"`, `"ſtatus":"complete"`, 1), "unavailable"},
		{"root escaped duplicate", strings.Replace(good, `"status":"complete"`, `"status":"none","\u0073tatus":"complete"`, 1), "unavailable"},
		{"registration duplicate", strings.Replace(good, `"ip":"203.0.113.20"`, `"ip":"bad","ip":"203.0.113.20"`, 1), "unavailable"},
		{"registration alias", strings.Replace(good, `"match_method":`, `"MATCH_METHOD":`, 1), "unavailable"},
		{"registration escaped duplicate", strings.Replace(good, `"audit_log_ids":[7]`, `"audit_log_ids":[8],"audit_log_\u0069ds":[7]`, 1), "unavailable"},
		{"source duplicate", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","status":"confirmed"`, 1), "unavailable"},
		{"source alias", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","STATUS":"confirmed"`, 1), "unavailable"},
		{"source unicode fold", strings.Replace(good, `"status":"confirmed"`, `"ſtatus":"confirmed"`, 1), "unavailable"},
		{"source escaped duplicate", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","\u0073tatus":"confirmed"`, 1), "unavailable"},
		{"source kind duplicate", strings.Replace(good, `"kind":"registration_audit"`, `"kind":"bad","kind":"registration_audit"`, 1), "unavailable"},
		{"source reference duplicate", strings.Replace(good, `"reference_ids":[7]`, `"reference_ids":[8],"reference_ids":[7]`, 1), "unavailable"},
		{"duplicate ignored key on sensitive object", strings.Replace(good, `"version":1`, `"other":1,"other":2,"version":1`, 1), "unavailable"},
		{"bad nested source type", strings.Replace(good, `"sources":[`, `"sources":[null,`, 1), "unavailable"},
		{"broken json", `{"version":1`, "unavailable"},
	}
	legacy := []UserRiskReason{{Key: "registration_ip", Score: 25, RegistrationIP: "203.0.113.20"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, versioned := ParseUserAssociationEvidence(tc.raw, legacy)
			if !versioned || e.Status != tc.want {
				t.Fatalf("status=%q versioned=%v want %q versioned", e.Status, versioned, tc.want)
			}
			if tc.want == "unavailable" && (e.Registration != nil || len(e.ConcurrentUserIDs) != 0 || len(e.Sources) != 0) {
				t.Fatal("ambiguous snapshot created an edge or fell back to legacy")
			}
			if tc.want == "complete" && (e.Registration == nil || e.Registration.IP != "203.0.113.20") {
				t.Fatal("valid saved evidence was lost")
			}
		})
	}
}

func TestUserAssociationEvidenceLegacyReasonAmbiguity(t *testing.T) {
	const good = `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.20"}]`
	for _, raw := range []string{"", "{}", " null "} {
		for _, tc := range []struct {
			name, reasons, want string
		}{
			{"valid legacy", good, "legacy"},
			{"escaped canonical legacy", strings.Replace(good, `"key":`, `"\u006bey":`, 1), "legacy"},
			{"duplicate key", strings.Replace(good, `"key":"registration_ip"`, `"key":"other","key":"registration_ip"`, 1), "unavailable"},
			{"folded alias", strings.Replace(good, `"score":25`, `"score":0,"ſcore":25`, 1), "unavailable"},
			{"escaped duplicate", strings.Replace(good, `"registration_ip":"203.0.113.20"`, `"registration_ip":"bad","registration_\u0069p":"203.0.113.20"`, 1), "unavailable"},
			{"duplicate unknown", strings.Replace(good, `"key":`, `"extra":1,"extra":2,"key":`, 1), "unavailable"},
			{"invalid reasons", `[`, "unavailable"},
		} {
			t.Run(fmt.Sprintf("%q/%s", raw, tc.name), func(t *testing.T) {
				e := UserAssociationEvidenceFromLog(storage.RelayUserAutoDisableLog{AssociationEvidenceJSON: raw, ReasonsJSON: tc.reasons})
				if e.Status != tc.want || (tc.want == "legacy") != (e.Registration != nil) {
					t.Fatalf("unsafe legacy projection status=%q registration=%v", e.Status, e.Registration != nil)
				}
			})
		}
	}
	// A valid versioned snapshot remains independent of ambiguous old reasons.
	raw, _ := json.Marshal(UserAssociationEvidence{Version: 1, Status: "none"})
	e := UserAssociationEvidenceFromLog(storage.RelayUserAutoDisableLog{AssociationEvidenceJSON: string(raw), ReasonsJSON: `[{"key":"a","key":"b"}]`})
	if e.Status != "none" {
		t.Fatalf("unrelated legacy reasons changed valid versioned evidence: %q", e.Status)
	}
}
