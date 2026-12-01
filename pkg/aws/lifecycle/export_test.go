package lifecycle

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// sizedLifecycleS3 is a bucket whose configuration also carries a
// TransitionDefaultMinimumObjectSize.
type sizedLifecycleS3 struct {
	rules   []types.LifecycleRule
	minSize types.TransitionDefaultMinimumObjectSize
	has     bool
}

func (f *sizedLifecycleS3) PutBucketLifecycleConfiguration(_ context.Context, in *s3.PutBucketLifecycleConfigurationInput, _ ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error) {
	f.rules, f.minSize, f.has = in.LifecycleConfiguration.Rules, in.TransitionDefaultMinimumObjectSize, true
	return &s3.PutBucketLifecycleConfigurationOutput{}, nil
}

func (f *sizedLifecycleS3) GetBucketLifecycleConfiguration(context.Context, *s3.GetBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error) {
	if !f.has {
		return nil, &smithy.GenericAPIError{Code: "NoSuchLifecycleConfiguration"}
	}
	return &s3.GetBucketLifecycleConfigurationOutput{Rules: f.rules, TransitionDefaultMinimumObjectSize: f.minSize}, nil
}

func (f *sizedLifecycleS3) DeleteBucketLifecycle(context.Context, *s3.DeleteBucketLifecycleInput, ...func(*s3.Options)) (*s3.DeleteBucketLifecycleOutput, error) {
	f.rules, f.minSize, f.has = nil, "", false
	return &s3.DeleteBucketLifecycleOutput{}, nil
}

func sizedRule() types.LifecycleRule {
	return types.LifecycleRule{
		ID: aws.String("big-objects"), Status: types.ExpirationStatusEnabled,
		Filter: &types.LifecycleRuleFilter{ObjectSizeGreaterThan: aws.Int64(9_007_199_254_740_993)}, // not a float64
		Transitions: []types.Transition{{Date: aws.Time(time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)),
			StorageClass: types.TransitionStorageClassGlacierIr}},
	}
}

// TestExportConfiguration_Shape pins the #996 export format: S3's field names,
// no null or empty fields, and integers kept exact.
func TestExportConfiguration_Shape(t *testing.T) {
	f := &sizedLifecycleS3{rules: []types.LifecycleRule{sizedRule()}, minSize: types.TransitionDefaultMinimumObjectSizeVariesByStorageClass, has: true}
	data, n, err := NewManager(f, "b").ExportConfiguration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("n = %d, want 1", n)
	}
	s := string(data)
	for _, want := range []string{`"Rules"`, `"ID": "big-objects"`, `"ObjectSizeGreaterThan": 9007199254740993`,
		`"Date": "2027-03-01T00:00:00Z"`, `"StorageClass": "GLACIER_IR"`, `"TransitionDefaultMinimumObjectSize": "varies_by_storage_class"`} {
		if !strings.Contains(s, want) {
			t.Errorf("export lacks %s:\n%s", want, s)
		}
	}
	for _, bad := range []string{"null", "[]", `"Expiration"`} {
		if strings.Contains(s, bad) {
			t.Errorf("export carries an unset field (%s):\n%s", bad, s)
		}
	}
	if !IsExportedConfiguration(data) {
		t.Error("IsExportedConfiguration(export) = false")
	}

	// Round trip, including the bucket-wide minimum size.
	g := &sizedLifecycleS3{}
	if _, err := NewManager(g, "b").ImportConfiguration(context.Background(), data); err != nil {
		t.Fatal(err)
	}
	if len(g.rules) != 1 || aws.ToInt64(g.rules[0].Filter.ObjectSizeGreaterThan) != 9_007_199_254_740_993 {
		t.Errorf("imported rules = %+v", g.rules)
	}
	if g.minSize != f.minSize {
		t.Errorf("TransitionDefaultMinimumObjectSize = %q, want %q", g.minSize, f.minSize)
	}
}

// TestExportConfiguration_NoConfiguration: a bucket with no lifecycle
// configuration exports an empty rule list, which --import refuses rather than
// applying nothing.
func TestExportConfiguration_NoConfiguration(t *testing.T) {
	m := NewManager(&sizedLifecycleS3{}, "b")
	data, n, err := m.ExportConfiguration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || !strings.Contains(string(data), `"Rules": []`) {
		t.Errorf("export of an empty bucket = %d rules:\n%s", n, data)
	}
	if _, err := m.ImportConfiguration(context.Background(), data); err == nil {
		t.Error("importing an empty export succeeded")
	}
}

// TestParseExportedConfiguration_Rejects: a misspelt field or a bad status is an
// error, not a rule silently missing a field.
func TestParseExportedConfiguration_Rejects(t *testing.T) {
	for name, in := range map[string]string{
		"unknown field": `{"Rules":[{"ID":"a","Status":"Enabled","Expiraton":{"Days":1}}]}`,
		"bad status":    `{"Rules":[{"ID":"a","Status":"enabled"}]}`,
		"not json":      `{"Rules":`,
	} {
		if _, err := ParseExportedConfiguration([]byte(in)); err == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
	if IsExportedConfiguration([]byte(`{"id":"t","rules":[]}`)) {
		t.Error("a template was taken for an export")
	}
}

// TestApplyPolicy_KeepsMinimumObjectSize: applying a template used to drop the
// bucket's TransitionDefaultMinimumObjectSize, since the put that merges the
// rules didn't carry it.
func TestApplyPolicy_KeepsMinimumObjectSize(t *testing.T) {
	f := &sizedLifecycleS3{rules: []types.LifecycleRule{sizedRule()}, minSize: types.TransitionDefaultMinimumObjectSizeAllStorageClasses128k, has: true}
	m := NewManager(f, "b")
	if err := m.ApplyPolicy(context.Background(), GetPredefinedTemplates()[0]); err != nil {
		t.Fatal(err)
	}
	if f.minSize != types.TransitionDefaultMinimumObjectSizeAllStorageClasses128k {
		t.Errorf("after ApplyPolicy: TransitionDefaultMinimumObjectSize = %q", f.minSize)
	}
	if err := m.RemovePolicy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.minSize != types.TransitionDefaultMinimumObjectSizeAllStorageClasses128k {
		t.Errorf("after RemovePolicy: TransitionDefaultMinimumObjectSize = %q", f.minSize)
	}
}

// TestImportConfiguration_ManagedRules: a file holding CargoShip rules replaces
// the bucket's CargoShip rules (one template at a time); a file with none, such
// as ghostship's abort-multipart rule, leaves them in place.
func TestImportConfiguration_ManagedRules(t *testing.T) {
	ctx := context.Background()
	template := types.LifecycleRule{ID: aws.String("cargoship-fast-access"), Status: types.ExpirationStatusEnabled,
		Filter: &types.LifecycleRuleFilter{Prefix: aws.String("p/")}, Transitions: []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassStandardIa}}}
	abort := `{"Rules":[{"ID":"abort-incomplete-multipart-uploads","Status":"Enabled","Filter":{"Prefix":""},` +
		`"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":7}}]}`
	f := &sizedLifecycleS3{rules: []types.LifecycleRule{template}, has: true}
	if _, err := NewManager(f, "b").ImportConfiguration(ctx, []byte(abort)); err != nil {
		t.Fatal(err)
	}
	if ids := ruleIDs(f.rules); !ids["cargoship-fast-access"] || !ids["abort-incomplete-multipart-uploads"] {
		t.Errorf("importing a file with no CargoShip rule dropped the template: %v", ids)
	}

	backup := `{"Rules":[{"ID":"cargoship-archive-optimization","Status":"Enabled","Filter":{"Prefix":"p/"},` +
		`"Transitions":[{"Days":90,"StorageClass":"GLACIER"}]}]}`
	if _, err := NewManager(f, "b").ImportConfiguration(ctx, []byte(backup)); err != nil {
		t.Fatal(err)
	}
	ids := ruleIDs(f.rules)
	if ids["cargoship-fast-access"] || !ids["cargoship-archive-optimization"] || !ids["abort-incomplete-multipart-uploads"] {
		t.Errorf("a file with a CargoShip rule must replace the bucket's CargoShip rules and keep the others: %v", ids)
	}
}
