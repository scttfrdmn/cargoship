package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// writerStorageClass returns the storage class a writer stores its data in,
// in S3's spelling (#1532): --storage-class when it was given, else the config
// file's storage.default_storage_class, else the flag's default. The file's
// class was the default of upload and sync only (#989); create upload,
// migrate and ghostship run stored in STANDARD whatever it said.
//
// A class S3 doesn't have is a usage error. When the file named it, the error
// names the key and the file, since no --storage-class was given.
func writerStorageClass(cmd *cobra.Command, flagClass string, s *config.FileSettings) (string, error) {
	if cmd.Flags().Changed("storage-class") || s == nil || s.StorageClass == "" {
		return validateStorageClassFlag(flagClass)
	}
	class, err := validateStorageClassFlag(s.StorageClass)
	if err != nil {
		return "", fmt.Errorf("%w: %s sets storage.default_storage_class %q, which is not a storage class "+
			"(STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, GLACIER_IR or DEEP_ARCHIVE); "+
			"fix it, or pass --storage-class", ErrUsage, s.Path, s.StorageClass)
	}
	return class, nil
}
