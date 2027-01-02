package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestWriterIAMPolicy(t *testing.T) {
	const bucket = "my-bucket"

	t.Run("writer with kms", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: bucket, DataPrefix: "backups/writers/lab-nas-1", KMSKeyARN: "arn:aws:kms:us-west-2:111122223333:key/abcd",
		})
		if err != nil {
			t.Fatalf("WriterIAMPolicy: %v", err)
		}
		assertNoDestructive(t, out)

		var doc struct {
			Version   string
			Statement []struct {
				Sid       string
				Effect    string
				Action    []string
				Resource  string
				Condition map[string]map[string][]string
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("emitted policy is not valid JSON: %v\n%s", err, out)
		}
		if doc.Version != "2012-10-17" {
			t.Errorf("Version=%q, want 2012-10-17", doc.Version)
		}
		if len(doc.Statement) != 6 {
			t.Fatalf("want 6 statements (objects, list, its rooted twin's list, its other spellings' list, bucket "+
				"encryption, kms), got %d", len(doc.Statement))
		}
		obj := doc.Statement[0]
		if obj.Effect != "Allow" || obj.Resource != "arn:aws:s3:::my-bucket/backups/writers/lab-nas-1/*" {
			t.Errorf("object statement = %+v", obj)
		}
		// #1077: PutObjectTagging, or S3 denies every chunk PUT of a writer
		// that opts in to the lifecycle chunk tag (tag_chunks).
		if !hasAll(obj.Action, "s3:PutObject", "s3:PutObjectTagging", "s3:GetObject", "s3:AbortMultipartUpload") {
			t.Errorf("object actions = %v", obj.Action)
		}
		list := doc.Statement[1]
		if list.Resource != "arn:aws:s3:::my-bucket" {
			t.Errorf("list resource = %q, want bucket ARN", list.Resource)
		}
		if got := list.Condition["StringLike"]["s3:prefix"]; strings.Join(got, " ") != "backups/writers/lab-nas-1/*" {
			t.Errorf("list s3:prefix condition = %v", got)
		}
		// #3167 review: and, in a statement of its own (#3250 review), its
		// rooted twin, where the writer looks for an upload a release before
		// v0.58.0 stored.
		if twin := doc.Statement[2]; twin.Resource != "arn:aws:s3:::my-bucket" ||
			strings.Join(twin.Condition["StringLike"]["s3:prefix"], " ") != "/backups/writers/lab-nas-1/*" {
			t.Errorf("rooted twin's list statement = %+v", twin)
		}
		// #3251 delta review: and, in another, the uploads/ trees under its
		// other spellings outside its own, where its check that a new
		// version's ID is unused looks (manifest.CheckOldLayouts).
		if spelled := doc.Statement[3]; spelled.Sid != "WriterListOtherSpellings" ||
			spelled.Resource != "arn:aws:s3:::my-bucket" || strings.Join(spelled.Action, ",") != "s3:ListBucket" ||
			strings.Join(spelled.Condition["StringLike"]["s3:prefix"], " ") != "./backups/writers/lab-nas-1/uploads/* "+
				"backups//writers/lab-nas-1/uploads/* backups/./writers/lab-nas-1/uploads/* "+
				"backups/writers//lab-nas-1/uploads/* backups/writers/./lab-nas-1/uploads/*" {
			t.Errorf("other spellings' list statement = %+v", spelled)
		}
		if enc := doc.Statement[4]; enc.Resource != "arn:aws:s3:::my-bucket" || strings.Join(enc.Action, ",") != "s3:GetEncryptionConfiguration" {
			t.Errorf("bucket encryption statement = %+v", enc)
		}
		kms := doc.Statement[5]
		if kms.Resource != "arn:aws:kms:us-west-2:111122223333:key/abcd" {
			t.Errorf("kms resource = %q", kms.Resource)
		}
		if !hasAll(kms.Action, "kms:GenerateDataKey", "kms:Decrypt") {
			t.Errorf("kms actions = %v", kms.Action)
		}
	})

	t.Run("writer without kms omits the kms statement", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket, DataPrefix: "backups/writers/w1"})
		if err != nil {
			t.Fatal(err)
		}
		assertNoDestructive(t, out)
		if strings.Contains(out, "kms:") {
			t.Errorf("no-kms policy should not mention kms:\n%s", out)
		}
		if n := strings.Count(out, `"Sid"`); n != 5 {
			t.Errorf("want 5 statements without kms (objects, list, its rooted twin's list, its other spellings' "+
				"list, bucket encryption), got %d", n)
		}
	})

	t.Run("empty prefix scopes to the whole bucket with no prefix condition", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, `"arn:aws:s3:::my-bucket/*"`) {
			t.Errorf("empty prefix should scope objects to bucket/*:\n%s", out)
		}
		if strings.Contains(out, "s3:prefix") {
			t.Errorf("empty prefix should emit no s3:prefix condition:\n%s", out)
		}
	})

	t.Run("control prefix adds a read-only config statement (#614)", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: bucket, DataPrefix: "backups/writers/w1", ControlPrefix: "backups/fleet/w1",
		})
		if err != nil {
			t.Fatal(err)
		}
		assertNoDestructive(t, out)
		var doc struct {
			Statement []struct {
				Sid      string
				Action   []string
				Resource policyResource
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		var cfg *struct {
			Sid      string
			Action   []string
			Resource policyResource
		}
		for i := range doc.Statement {
			if doc.Statement[i].Sid == "WriterConfigRead" {
				cfg = &doc.Statement[i]
			}
		}
		if cfg == nil {
			t.Fatalf("expected a WriterConfigRead statement:\n%s", out)
		}
		// #1610: the config and its signature, by exact key.
		if got := strings.Join(cfg.Resource, ","); got != "arn:aws:s3:::my-bucket/backups/fleet/w1/config.yaml,"+
			"arn:aws:s3:::my-bucket/backups/fleet/w1/config.yaml.sig" {
			t.Errorf("config-read resource = %q", got)
		}
		if len(cfg.Action) != 1 || cfg.Action[0] != "s3:GetObject" {
			t.Errorf("config-read must be GetObject-only, got %v", cfg.Action)
		}
	})

	t.Run("write-only omits GetObject-on-data and direct Decrypt (#613, #990)", func(t *testing.T) {
		const key = "arn:aws:kms:us-west-2:111122223333:key/abcd"
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: bucket, DataPrefix: "backups/writers/w1", ControlPrefix: "backups/fleet/w1",
			KMSKeyARN: key, WriteOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertNoDestructive(t, out)

		var doc struct {
			Statement []struct {
				Sid       string
				Action    []string
				Resource  policyResource
				Condition map[string]map[string][]string
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		byid := map[string][]string{}
		for _, s := range doc.Statement {
			byid[s.Sid] = s.Action
			// #990: SSE-KMS multipart needs kms:Decrypt. It may only be granted
			// through S3, never for the writer to call KMS itself.
			if hasAll(s.Action, "kms:Decrypt") {
				if len(s.Resource) != 1 || s.Resource[0] != key {
					t.Errorf("%s: kms:Decrypt on %q, want only the fleet key", s.Sid, s.Resource)
				}
				if got := s.Condition["StringLike"]["kms:ViaService"]; len(got) != 1 || got[0] != "s3.*.amazonaws.com" {
					t.Errorf("%s: write-only kms:Decrypt must be conditioned on kms:ViaService s3, got %v", s.Sid, s.Condition)
				}
			}
		}
		// Data object statement is PutObject, plus the PutObjectTagging the
		// opt-in chunk tag needs (#1077). Nothing that reads or deletes.
		if got := byid["WriterObjectAccess"]; len(got) != 2 || !hasAll(got, "s3:PutObject", "s3:PutObjectTagging") {
			t.Errorf("write-only data actions = %v, want [s3:PutObject s3:PutObjectTagging]", got)
		}
		// GetObject is allowed ONLY on the config control prefix and the
		// writer's own manifests (#1561), never on data.
		if strings.Contains(out, `"arn:aws:s3:::my-bucket/backups/writers/w1/*"`) &&
			hasAll(byid["WriterObjectAccess"], "s3:GetObject") {
			t.Error("write-only must not grant GetObject on the data prefix")
		}
		// GenerateDataKey for direct use (manifest envelope encryption) ...
		if got := byid["WriterKMS"]; len(got) != 1 || got[0] != "kms:GenerateDataKey" {
			t.Errorf("write-only KMS actions = %v, want [kms:GenerateDataKey]", got)
		}
		// ... and Decrypt through S3, or every SSE-KMS multipart upload is denied.
		if got := byid["WriterKMSDecryptViaS3"]; len(got) != 1 || got[0] != "kms:Decrypt" {
			t.Errorf("write-only KMS-via-S3 actions = %v, want [kms:Decrypt]", got)
		}
		// Config read is still present (GetObject on the control prefix).
		if got := byid["WriterConfigRead"]; len(got) != 1 || got[0] != "s3:GetObject" {
			t.Errorf("write-only config-read = %v, want [s3:GetObject]", got)
		}
	})

	// #1561: the write-only writer reads its own manifests, and nothing else
	// under its prefix: it lists its own prefix to tell a deleted manifest
	// (404) from a denied one (403), and to confirm the version it builds on
	// is still stored. The whole policy `ghostship init` writes is pinned, so
	// any change to what a writer may do shows up here.
	t.Run("write-only policy as ghostship init writes it (#1561)", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: "fleet-bucket", DataPrefix: "writers/w1", ControlPrefix: "base/fleet/w1",
			KMSKeyARN: "arn:aws:kms:us-west-2:111122223333:key/abcd", WriteOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertNoDestructive(t, out)
		golden, err := os.ReadFile(filepath.Join("testdata", "writer-policy-write-only.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := out+"\n", string(golden); got != want {
			t.Errorf("write-only policy changed.\ngot:\n%s\nwant (testdata/writer-policy-write-only.json):\n%s", got, want)
		}
	})

	t.Run("write-only manifest read at a bucket root (#1561)", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket, WriteOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{`"Resource": "arn:aws:s3:::my-bucket/uploads/*/files/*"`}
		for _, name := range manifestObjectNames {
			want = append(want, `"arn:aws:s3:::my-bucket/uploads/*/`+name+`"`)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("policy lacks %s:\n%s", w, out)
			}
		}
	})

	// #1561: IAM's "*" crosses "/", so a pattern like uploads/*/manifest.*
	// would let a writer read any object under an upload named manifest.<x>:
	// a file of a direct upload in the layout before #1020, which sits at
	// uploads/<id>/<path> (k8s/manifest.yaml), or an object type added later.
	// The read is by exact manifest name only. Every key below is checked
	// against the policy with IAM's own matching.
	t.Run("write-only GetObject reaches the manifests and nothing else (#1561)", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{
			Bucket: "fleet-bucket", DataPrefix: "writers/w1", ControlPrefix: "base/fleet/w1", WriteOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		const up = "arn:aws:s3:::fleet-bucket/writers/w1/uploads/20261204-0123456789abcdef/"
		for _, name := range manifestObjectNames {
			if !canGetObject(t, out, up+name) {
				t.Errorf("the writer can't read its manifest %s", name)
			}
		}
		for _, key := range []string{
			up + "k8s/manifest.yaml",                                          // a legacy direct upload's file
			up + "k8s/manifest.json.bak",                                      // named like a manifest, but not one
			up + "manifest.yaml",                                              // a future object type
			up + "shard-0/chunk-1",                                            // a chunk
			up + "shard-0/chunk-1.tar.zst",                                    // a chunk
			up + "files/web/manifest.json",                                    // a direct upload's file named like a manifest
			up + "files/manifest.json.gz",                                     // the same, at the top of files/
			"arn:aws:s3:::fleet-bucket/writers/w1/status.json",                // the writer's heartbeat
			"arn:aws:s3:::fleet-bucket/writers/w2/uploads/u/manifest.json.gz", // another writer
		} {
			if canGetObject(t, out, key) {
				t.Errorf("the writer can read %s", key)
			}
		}
		// What remains, said plainly in the docs: a legacy direct upload's
		// file whose name is exactly a manifest's.
		if !canGetObject(t, out, up+"k8s/manifest.json") {
			t.Error("the documented residual changed: a legacy direct file named exactly manifest.json is readable")
		}
	})

	t.Run("read-write policy is unchanged by #1561", func(t *testing.T) {
		out, err := WriterIAMPolicy(WriterPolicyOptions{Bucket: bucket, DataPrefix: "backups/writers/w1"})
		if err != nil {
			t.Fatal(err)
		}
		for _, sid := range []string{"WriterManifestRead", "WriterNoDataRead"} {
			if strings.Contains(out, sid) {
				t.Errorf("the read-write policy already reads its whole prefix; it has no %s:\n%s", sid, out)
			}
		}
	})

	// #3064: a writer whose config names no KMS key stores its data under
	// the bucket's default encryption. After it loses its manifest cache, a
	// cycle that would store a version under a weaker key than the watch
	// path's newest is refused unless the writer shows that the default is
	// a customer managed key (#3001), which it reads with
	// s3:GetEncryptionConfiguration. Both policies grant that read, on the
	// bucket alone: it returns the bucket's encryption configuration, no
	// object data, and nothing grants a write of it. It has no s3:prefix
	// condition, as the list has: S3 sets that key on a listing only, so a
	// statement conditioned on it would grant no read of the default.
	t.Run("both policies read the bucket's default encryption, and only that (#3064)", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			o    WriterPolicyOptions
			arn  string
		}{
			{"write-only", WriterPolicyOptions{Bucket: bucket, DataPrefix: "backups/writers/w1",
				ControlPrefix: "backups/fleet/w1", KMSKeyARN: "arn:aws:kms:us-west-2:111122223333:key/abcd", WriteOnly: true},
				"arn:aws:s3:::my-bucket"},
			{"read-back", WriterPolicyOptions{Bucket: bucket, DataPrefix: "backups/writers/w1", ControlPrefix: "backups/fleet/w1"},
				"arn:aws:s3:::my-bucket"},
			{"write-only at a bucket root", WriterPolicyOptions{Bucket: bucket, WriteOnly: true}, "arn:aws:s3:::my-bucket"},
			{"write-only in GovCloud", WriterPolicyOptions{Bucket: bucket, DataPrefix: "writers/w1", Region: "us-gov-west-1",
				WriteOnly: true}, "arn:aws-us-gov:s3:::my-bucket"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := WriterIAMPolicy(tc.o)
				if err != nil {
					t.Fatal(err)
				}
				assertNoDestructive(t, out)
				var doc struct {
					Statement []struct {
						Sid       string
						Effect    string
						Action    []string
						Resource  policyResource
						Condition map[string]map[string][]string
					}
				}
				if err := json.Unmarshal([]byte(out), &doc); err != nil {
					t.Fatalf("invalid JSON: %v", err)
				}
				found := 0
				for _, s := range doc.Statement {
					if !hasAll(s.Action, "s3:GetEncryptionConfiguration") {
						continue
					}
					found++
					if s.Sid != "WriterBucketEncryptionRead" || s.Effect != "Allow" {
						t.Errorf("the read of the default is %s %s, want Allow WriterBucketEncryptionRead", s.Effect, s.Sid)
					}
					if len(s.Action) != 1 {
						t.Errorf("%s grants %v, want only s3:GetEncryptionConfiguration", s.Sid, s.Action)
					}
					if len(s.Resource) != 1 || s.Resource[0] != tc.arn {
						t.Errorf("%s is on %v, want only the bucket, %s", s.Sid, s.Resource, tc.arn)
					}
					if len(s.Condition) != 0 {
						t.Errorf("%s has condition %v, which a read of the default never meets", s.Sid, s.Condition)
					}
				}
				if found != 1 {
					t.Errorf("want one statement that reads the bucket's default encryption, got %d:\n%s", found, out)
				}
			})
		}
	})

	t.Run("empty bucket errors", func(t *testing.T) {
		if _, err := WriterIAMPolicy(WriterPolicyOptions{DataPrefix: "p"}); err == nil {
			t.Error("empty bucket should error")
		}
	})
}

// policyResource decodes a statement's Resource, a string or a list.
type policyResource []string

func (r *policyResource) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*r = policyResource{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*r = many
	return nil
}

// iamGlob reports whether resource matches the IAM resource pattern, where
// "*" matches any run of characters, "/" included, and "?" any one.
func iamGlob(pattern, resource string) bool {
	re := "^" + strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern)) + "$"
	return regexp.MustCompile(re).MatchString(resource)
}

// canGetObject reports whether policy lets its holder s3:GetObject the
// object ARN resource, as IAM decides it for unconditioned statements: some
// Allow names the action and matches, and no Deny does.
func canGetObject(t *testing.T, policy, resource string) bool {
	t.Helper()
	var doc struct {
		Statement []struct {
			Effect    string
			Action    []string
			Resource  policyResource
			Condition map[string]map[string][]string
		}
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	allowed := false
	for _, s := range doc.Statement {
		if !hasAll(s.Action, "s3:GetObject") {
			continue
		}
		if len(s.Condition) > 0 {
			t.Fatalf("a GetObject statement with a condition needs a real evaluator: %+v", s)
		}
		for _, p := range s.Resource {
			if !iamGlob(p, resource) {
				continue
			}
			if s.Effect == "Deny" {
				return false
			}
			allowed = true
		}
	}
	return allowed
}

func TestIAMGlob(t *testing.T) {
	for _, tc := range []struct {
		pattern, resource string
		want              bool
	}{
		{"a/*/m.json", "a/x/m.json", true},
		{"a/*/m.json", "a/x/y/m.json", true}, // "*" crosses "/"
		{"a/*/m.json", "a/x/m.json.gz", false},
		{"a/*/m.*", "a/x/k8s/m.yaml", true},
		{"a/?/m", "a/x/m", true},
		{"a/?/m", "a/xy/m", false},
		{"a.b/*", "aXb/c", false}, // "." is literal
	} {
		if got := iamGlob(tc.pattern, tc.resource); got != tc.want {
			t.Errorf("iamGlob(%q, %q) = %v, want %v", tc.pattern, tc.resource, got, tc.want)
		}
	}
}

// assertNoDestructive is the core safety invariant: an emitted writer policy must
// never grant a delete, a wildcard, or KMS encrypt/beyond the two named actions.
func assertNoDestructive(t *testing.T, policy string) {
	t.Helper()
	for _, forbidden := range []string{
		"s3:DeleteObject", "s3:DeleteObjects", "s3:DeleteBucket",
		"kms:Encrypt", "s3:*", "kms:*",
		"s3:PutEncryptionConfiguration", // #3064: it reads the bucket's default, and never sets it
	} {
		if strings.Contains(policy, forbidden) {
			t.Errorf("policy must not grant %q; got:\n%s", forbidden, policy)
		}
	}
}

func hasAll(have []string, want ...string) bool {
	set := make(map[string]bool, len(have))
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}
