//go:build e2e

// End-to-end regression for #1085: upload --dvc-auto annotates each file with
// the dvc.yaml stage that outputs it, so dvc stages and restore --dvc-stage
// find them. The annotation compared each entry's absolute path with the
// repository-relative outs of dvc.yaml, matched nothing, and both commands
// found no stages.
package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// dvcAutoYAML is a real pipeline: a directory out, a file out, a map-form out
// with cache: false, and deps that are no stage's output.
const dvcAutoYAML = `stages:
  prepare:
    cmd: python prepare.py raw data/prepared
    deps:
      - prepare.py
      - raw
    outs:
      - data/prepared
  train:
    cmd: python train.py data/prepared model.pkl
    deps:
      - train.py
      - data/prepared
    outs:
      - model.pkl
      - metrics.json:
          cache: false
`

func TestDVCAuto_AnnotatesStages(t *testing.T) {
	const bucket = "dvc-auto-e2e"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	files := map[string]string{
		"dvc.yaml":                dvcAutoYAML,
		"prepare.py":              "# cargoship-dvc-auto prepare\n",
		"train.py":                "# cargoship-dvc-auto train\n",
		"raw/input.csv":           "cargoship-dvc-auto,raw\n",
		"data/prepared/train.csv": "cargoship-dvc-auto,train\n",
		"data/prepared/test.csv":  "cargoship-dvc-auto,test\n",
		"model.pkl":               "cargoship-dvc-auto model\n",
		"metrics.json":            "{\"cargoship-dvc-auto\": 1}\n",
	}
	for rel, content := range files {
		p := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		writeFile(t, p, content)
	}
	dest := "s3://" + bucket + "/archives"
	out := runCargoship(t, "upload", src, dest, "--region", "us-east-1", "--dvc-auto")
	url := dest + "/uploads/" + extractUploadID(t, out)

	raw := runCargoship(t, "dvc", "stages", url, "--region", "us-east-1", "--json")
	var stages map[string]int
	if err := json.Unmarshal([]byte(raw), &stages); err != nil {
		t.Fatalf("dvc stages --json: %v\n%s", err, raw)
	}
	if want := map[string]int{"prepare": 2, "train": 2}; !reflect.DeepEqual(stages, want) {
		t.Fatalf("dvc stages = %v, want %v", stages, want)
	}

	restoreDir := t.TempDir()
	runCargoship(t, "restore", url, restoreDir, "--region", "us-east-1", "--dvc-stage", "prepare")
	for _, name := range []string{"train.csv", "test.csv"} {
		if findFileByBaseOrEmpty(restoreDir, name) == "" {
			t.Errorf("restore --dvc-stage prepare did not restore %s", name)
		}
	}
	if findFileByBaseOrEmpty(restoreDir, "model.pkl") != "" {
		t.Error("restore --dvc-stage prepare restored train's model.pkl")
	}
}
