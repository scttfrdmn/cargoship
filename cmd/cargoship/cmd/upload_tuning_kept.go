package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// keptMode is the transfer mode an upload keeps whatever its direct-mode
// tuning flags say, for droppedTuningNotice (#2937): the mode of the upload
// a resume continues (resumed: the one its state records, or, for a state
// that records none, the one its stored objects show, listed), whose upload
// ID is uploadID; or else the mode of the dataset an --incremental builds on
// (dataset), unless a mode flag chose the mode outright (modeChosen:
// --direct-upload=false, --direct-upload-threshold-mb 0, --direct-upload or
// --force-direct-upload).
type keptMode struct {
	resumed, listed, uploadID string
	dataset                   string
	modeChosen                bool
}

// mode is the mode k keeps and what keeps it; "" when nothing does.
func (k keptMode) mode() (mode, keeper string) {
	switch {
	case k.resumed != "":
		return k.resumed, fmt.Sprintf("upload %s, which this run resumes,", k.uploadID)
	case k.listed != "":
		return k.listed, fmt.Sprintf("upload %s, which this run resumes,", k.uploadID)
	case k.dataset != "" && !k.modeChosen:
		return k.dataset, "the dataset this version builds on"
	}
	return "", ""
}

// droppedTuningNotice is the warning upload prints on stderr when a
// direct-mode tuning flag it was given isn't used because the mode k keeps
// fixes the mode (#2937): --direct-upload-threshold-mb chooses the mode only
// when nothing else does, and --direct-upload-workers sizes direct mode
// only. #2895 refuses them where the command line alone says they can't
// apply; the dataset's mode and a resumed upload's are read only at run time,
// and each flag was dropped there without a word. A flag that wasn't given
// isn't named, nor one at 0, which asks for nothing (directTuningRefusal).
// "" when no flag is dropped.
func droppedTuningNotice(cmd *cobra.Command, k keptMode) string {
	mode, keeper := k.mode()
	if mode == "" {
		return ""
	}
	flags := cmd.Flags()
	var dropped []string
	if threshold, _ := flags.GetInt("direct-upload-threshold-mb"); flags.Changed("direct-upload-threshold-mb") && threshold != 0 {
		dropped = append(dropped, fmt.Sprintf("--direct-upload-threshold-mb %d", threshold))
	}
	workers, _ := flags.GetInt("direct-upload-workers")
	if mode == resume.TransferModeChunked && flags.Changed("direct-upload-workers") && workers != 0 {
		dropped = append(dropped, fmt.Sprintf("--direct-upload-workers %d", workers))
	}
	if len(dropped) == 0 {
		return ""
	}
	how, keeps := "stores each file as its own object", "an incremental keeps its dataset's transfer mode"
	if mode == resume.TransferModeChunked {
		how = "packs its files into chunks"
	}
	if k.resumed != "" || k.listed != "" {
		keeps = "a resume keeps that"
	}
	verb := "isn't"
	if len(dropped) > 1 {
		verb = "aren't"
	}
	return fmt.Sprintf(modeMixWarningPrefix+"%s %s used: %s %s, and %s\n", strings.Join(dropped, " and "), verb, keeper, how, keeps)
}
