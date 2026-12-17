package s3

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/staging"
)

// TestNewStagingTransporter_RefusesANegativeDepthOrConcurrency pins I1 of
// #2510's review. A 0 StageAheadChunks or Concurrency takes a default, 3
// and 5 (see TestUploadWithStaging_StagesWithAnUnsetDepthOrConcurrency),
// but one under 0 is refused when the transporter is made, by the field's
// name. A negative depth was refused as "a staging queue depth of -2",
// which names no field the caller set, and a negative concurrency started
// no staging worker.
func TestNewStagingTransporter_RefusesANegativeDepthOrConcurrency(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		stageAhead, concurrency int
		want                    string
	}{
		{"a negative depth", -1, 4, "StageAheadChunks of -1"},
		{"a negative concurrency", 3, -1, "concurrency of -1"},
		{"unset", 0, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultStagingConfig()
			config.StageAheadChunks = tt.stageAhead
			var h records
			var st *StagingTransporter
			var err error
			require.NotPanics(t, func() {
				st, err = NewStagingTransporter(context.Background(), &s3.Client{}, awsconfig.S3Config{
					Bucket:             "test-bucket",
					MultipartChunkSize: 16 << 20,
					Concurrency:        tt.concurrency,
				}, config, slog.New(&h))
			})
			if st != nil {
				t.Cleanup(func() { _ = st.Stop() })
			}
			if tt.want == "" {
				require.NoError(t, err)
				// The defaults the 0s take, as the transporter logs them.
				var depth, workers any
				for _, rec := range h.all() {
					if rec.Message == "staging-enhanced S3 transporter initialized" {
						rec.Attrs(func(a slog.Attr) bool {
							switch a.Key {
							case "stage_ahead_chunks":
								depth = a.Value.Any()
							case "staging_workers":
								workers = a.Value.Any()
							}
							return true
						})
					}
				}
				assert.Equal(t, int64(3), depth, "stage_ahead_chunks")
				assert.Equal(t, int64(5), workers, "staging_workers")
				return
			}
			require.Error(t, err)
			assert.Nil(t, st)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// records is a slog.Handler that keeps what it is given.
type records struct {
	mu   sync.Mutex
	logs []slog.Record
}

func (h *records) Enabled(context.Context, slog.Level) bool { return true }
func (h *records) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, r)
	return nil
}
func (h *records) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *records) WithGroup(string) slog.Handler      { return h }

// all is what h has been given so far.
func (h *records) all() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.logs...)
}

// TestStagingRefusals_Log pins the summary #2481 logs for an upload's
// refusals, and the changes #2510's reviews asked for. A refusal of the cap
// or the queue being full is routine under load, and logs at Info, but only
// once the transporter has staged a part: until then a full cap or queue
// isn't load, and is a Warn. Every part of an upload refused was a Warn,
// which another upload holding the cap, as load does, made routine (round
// 2). A refusal of any other kind is a Warn, but for the stager's stopping
// once Stop is called. The line names the upload, keeps the first
// refusal's error as first_error, which the kind "error" doesn't collide
// with, and says what happened to the upload.
func TestStagingRefusals_Log(t *testing.T) {
	full := func(kind string) error { return &staging.StagingError{Type: kind, Message: "it is full"} }
	for _, tt := range []struct {
		name    string
		parts   int
		refused []error
		// nothing says the transporter had staged no part; stopped, that
		// Stop had been called.
		nothing, stopped bool
		failed           error
		level            slog.Level
		msg              string
		want             map[string]any // the attributes, those named here
		order            []string       // the kinds, in the order they are logged
	}{
		{name: "none refused", parts: 3},
		{name: "the cap full, a part staged", parts: 3, refused: []error{full("buffer_full"), full("buffer_full")},
			level: slog.LevelInfo, msg: "staging refused parts of the upload, which were uploaded directly",
			want: map[string]any{"parts": int64(3), "refused": int64(2), "buffer_full": int64(2), "first_error": "buffer_full: it is full"}},
		{name: "the queue full, a part staged", parts: 3, refused: []error{full("queue_full")},
			level: slog.LevelInfo, want: map[string]any{"queue_full": int64(1)}},
		{name: "every part refused, another upload's staged", parts: 2, refused: []error{full("buffer_full"), full("buffer_full")},
			level: slog.LevelInfo, want: map[string]any{"refused": int64(2)}},
		{name: "nothing staged, the cap full", parts: 2, refused: []error{full("buffer_full")}, nothing: true,
			level: slog.LevelWarn, want: map[string]any{"parts": int64(2), "refused": int64(1)}},
		{name: "nothing staged, the queue full", parts: 4,
			refused: []error{full("queue_full"), full("queue_full"), full("queue_full"), full("queue_full")}, nothing: true,
			level: slog.LevelWarn, want: map[string]any{"queue_full": int64(4)}},
		{name: "another kind", parts: 3, refused: []error{full("invalid_request")},
			level: slog.LevelWarn, want: map[string]any{"invalid_request": int64(1), "first_error": "invalid_request: it is full"}},
		{name: "not a StagingError", parts: 3, refused: []error{errors.New("boom"), errors.New("bang")},
			level: slog.LevelWarn, want: map[string]any{"error": int64(2), "first_error": "boom"}},
		{name: "the stager shut down", parts: 4, refused: []error{full("shut_down")},
			level: slog.LevelWarn, want: map[string]any{"shut_down": int64(1)}},
		{name: "stopped, the stager shut down", parts: 4, refused: []error{full("shut_down")}, stopped: true,
			level: slog.LevelInfo, want: map[string]any{"parts": int64(4), "shut_down": int64(1)}},
		{name: "stopped, the stager inactive, nothing staged", parts: 2, refused: []error{full("stager_inactive")},
			nothing: true, stopped: true, level: slog.LevelInfo},
		{name: "stopped, another kind", parts: 3, refused: []error{full("invalid_request")}, stopped: true,
			level: slog.LevelWarn},
		{name: "kinds in order, the first error kept", parts: 5, refused: []error{full("queue_full"), full("buffer_full")},
			level: slog.LevelInfo, want: map[string]any{"first_error": "queue_full: it is full"}, order: []string{"buffer_full", "queue_full"}},
		{name: "the upload failed", parts: 3, refused: []error{full("buffer_full")}, failed: errors.New("part 3 failed"),
			level: slog.LevelInfo, msg: "staging refused parts of an upload that failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var h records
			r := stagingRefusals{parts: tt.parts, nothingStaged: tt.nothing, stopped: tt.stopped}
			for _, err := range tt.refused {
				r.add(err)
			}
			r.log(slog.New(&h), "archives/a.tar.zst", "upload-1", tt.failed)
			if len(tt.refused) == 0 {
				assert.Empty(t, h.logs, "no refusals, no line")
				return
			}
			require.Len(t, h.logs, 1)
			rec := h.logs[0]
			assert.Equal(t, tt.level, rec.Level)
			if tt.msg != "" {
				assert.Equal(t, tt.msg, rec.Message)
			}
			attrs := map[string]any{}
			var keys []string
			rec.Attrs(func(a slog.Attr) bool {
				v := a.Value.Resolve()
				if v.Kind() == slog.KindAny {
					if err, ok := v.Any().(error); ok {
						attrs[a.Key] = err.Error()
						keys = append(keys, a.Key)
						return true
					}
				}
				attrs[a.Key] = v.Any()
				keys = append(keys, a.Key)
				return true
			})
			assert.Len(t, attrs, len(keys), "a key logged twice: %v", keys)
			assert.Equal(t, "archives/a.tar.zst", attrs["key"])
			assert.Equal(t, "upload-1", attrs["upload_id"])
			for k, v := range tt.want {
				assert.Equal(t, v, attrs[k], "%s", k)
			}
			if tt.order != nil {
				var got []string
				for _, k := range keys {
					for _, kind := range tt.order {
						if k == kind {
							got = append(got, k)
						}
					}
				}
				assert.Equal(t, tt.order, got)
			}
		})
	}
}
