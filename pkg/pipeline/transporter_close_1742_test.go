package pipeline

import (
	"context"
	"errors"
	"testing"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// callerTransporter1742 is a transporter a caller built itself. It is an
// io.Closer, and counts its Closes.
type callerTransporter1742 struct{ closes int }

func (c *callerTransporter1742) Upload(context.Context, s3transport.Archive) (*s3transport.UploadResult, error) {
	return nil, errors.New("cargoship-test 1742: not used")
}

func (c *callerTransporter1742) GetConfig() awsconfig.S3Config { return awsconfig.S3Config{} }

func (c *callerTransporter1742) Close() error {
	c.closes++
	return nil
}

// TestCloseTransporter_ClosesOnlyItsOwn pins the #1742 follow-up to #1991:
// as a run returns it closes a transporter NewPipelineTransporter made,
// ending its staging or adaptive goroutines, once however many runs use it,
// but leaves one the caller built open, though it is an io.Closer too. The
// caller may still use that one, and closing it is the caller's. Closing
// any io.Closer survived as a mutant.
func TestCloseTransporter_ClosesOnlyItsOwn(t *testing.T) {
	t.Run("the caller's io.Closer", func(t *testing.T) {
		tr := &callerTransporter1742{}
		p := &Pipeline{config: &PipelineConfig{Transporter: tr}}
		p.closeTransporter()
		p.closeTransporter()
		if tr.closes != 0 {
			t.Errorf("the caller's transporter was closed %d times, want 0", tr.closes)
		}
	})
	t.Run("NewPipelineTransporter's", func(t *testing.T) {
		stops := 0
		tr := &transporterAdapter{stop: func() error { stops++; return nil }}
		p := &Pipeline{config: &PipelineConfig{Transporter: tr}}
		p.closeTransporter()
		p.closeTransporter()
		if stops != 1 {
			t.Errorf("NewPipelineTransporter's transporter was stopped %d times, want 1", stops)
		}
	})
}
