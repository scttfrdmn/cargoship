package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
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
		if len(doc.Statement) != 3 {
			t.Fatalf("want 3 statements (objects, list, kms), got %d", len(doc.Statement))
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
		if got := list.Condition["StringLike"]["s3:prefix"]; len(got) != 1 || got[0] != "backups/writers/lab-nas-1/*" {
			t.Errorf("list s3:prefix condition = %v", got)
		}
		kms := doc.Statement[2]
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
		if n := strings.Count(out, `"Sid"`); n != 2 {
			t.Errorf("want 2 statements without kms, got %d", n)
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
				Resource string
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		var cfg *struct {
			Sid      string
			Action   []string
			Resource string
		}
		for i := range doc.Statement {
			if doc.Statement[i].Sid == "WriterConfigRead" {
				cfg = &doc.Statement[i]
			}
		}
		if cfg == nil {
			t.Fatalf("expected a WriterConfigRead statement:\n%s", out)
		}
		if cfg.Resource != "arn:aws:s3:::my-bucket/backups/fleet/w1/*" {
			t.Errorf("config-read resource = %q", cfg.Resource)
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
				Resource  string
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
				if s.Resource != key {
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
		for _, want := range []string{
			`"Resource": "arn:aws:s3:::my-bucket/uploads/*/manifest.*"`,
			`"Resource": "arn:aws:s3:::my-bucket/uploads/*/files/*"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("policy lacks %s:\n%s", want, out)
			}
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

	t.Run("empty bucket errors", func(t *testing.T) {
		if _, err := WriterIAMPolicy(WriterPolicyOptions{DataPrefix: "p"}); err == nil {
			t.Error("empty bucket should error")
		}
	})
}

// assertNoDestructive is the core safety invariant: an emitted writer policy must
// never grant a delete, a wildcard, or KMS encrypt/beyond the two named actions.
func assertNoDestructive(t *testing.T, policy string) {
	t.Helper()
	for _, forbidden := range []string{
		"s3:DeleteObject", "s3:DeleteObjects", "s3:DeleteBucket",
		"kms:Encrypt", "s3:*", "kms:*",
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
