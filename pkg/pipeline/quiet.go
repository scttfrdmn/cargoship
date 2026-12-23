package pipeline

import "github.com/scttfrdmn/cargoship/internal/termsafe"

// infof prints an informational line on stdout unless the run is quiet
// (PipelineConfig.Quiet, #1254). Warnings and errors use fmt directly, so
// --quiet never hides them.
func (p *Pipeline) infof(format string, args ...any) {
	if p != nil && p.config != nil && p.config.Quiet {
		return
	}
	termsafe.Printf(format, args...)
}
