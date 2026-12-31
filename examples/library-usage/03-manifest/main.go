// Example 3: Extracting Files from Chunks
//
// This example demonstrates how to extract individual files from CargoShip chunks.
// This is the core operation ObjectFS needs to provide file read access.
//
// Usage:
//   go run main.go <chunk-file.tar.zst> <file-path> <output-dir> <size>
//
// <size> is the size the manifest records for the file's tar member: the
// file's size, or for a part of a split file the part's length. A member
// whose header records another size holds other bytes than the manifest
// records, so it is refused (cargoship#3140).

package main

import (
	"archive/tar"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if len(os.Args) < 5 {
		log.Fatal("Usage: go run main.go <chunk-file.tar.zst> <file-path> <output-dir> <size>")
	}

	chunkPath := os.Args[1]
	filePath := os.Args[2]
	outputDir := os.Args[3]
	size, err := strconv.ParseInt(os.Args[4], 10, 64)
	if err != nil || size < 0 {
		log.Fatalf("The size must be a byte count, not %q", os.Args[4])
	}

	fmt.Println("═══════════════════════════════════════════════════════════")
	fmt.Println("CargoShip File Extraction")
	fmt.Println("═══════════════════════════════════════════════════════════")
	fmt.Printf("Chunk:          %s\n", filepath.Base(chunkPath))
	fmt.Printf("File to extract: %s\n", filePath)
	fmt.Printf("Output dir:     %s\n", outputDir)
	fmt.Println()

	// Verify chunk file exists
	if _, err := os.Stat(chunkPath); os.IsNotExist(err) { // #nosec G703 -- example CLI: the path is the user's own command-line argument
		log.Fatalf("Chunk file not found: %s", chunkPath)
	}

	// Create output directory
	if err := os.MkdirAll(outputDir, 0755); err != nil { // #nosec G703 -- example CLI: the path is the user's own command-line argument
		log.Fatalf("Failed to create output directory: %v", err)
	}

	// Extract the file
	fmt.Println("Opening chunk...")
	extractedPath, err := extractFileFromChunk(chunkPath, filePath, outputDir, size)
	if err != nil {
		log.Fatalf("Failed to extract file: %v", err)
	}

	fmt.Println()
	fmt.Println("✓ File extracted successfully!")
	fmt.Printf("  Output path: %s\n", extractedPath)

	// Verify extracted file
	info, err := os.Stat(extractedPath)
	if err != nil {
		log.Fatalf("Failed to stat extracted file: %v", err)
	}

	fmt.Printf("  Size:        %d bytes (%.2f KB)\n", info.Size(), float64(info.Size())/1024)
	fmt.Printf("  Modified:    %s\n", info.ModTime().Format("2006-01-02 15:04:05"))
	fmt.Println()

	// Display first few bytes if it's a text file
	if info.Size() > 0 && info.Size() < 1024*1024 { // < 1MB
		content, err := os.ReadFile(extractedPath)
		if err == nil && isPrintable(content[:min(100, len(content))]) {
			fmt.Println("File preview:")
			fmt.Println("─────────────────────────────────────────────────────────────")
			preview := string(content)
			if len(preview) > 200 {
				preview = preview[:200] + "..."
			}
			fmt.Println(preview)
		}
	}
}

// extractFileFromChunk extracts a specific file from a compressed tar chunk.
// size is the size the manifest records for its member.
func extractFileFromChunk(chunkPath, targetFile, outputDir string, size int64) (string, error) {
	// Open chunk file
	file, err := os.Open(chunkPath) // #nosec G703 -- example CLI: the path is the user's own command-line argument
	if err != nil {
		return "", fmt.Errorf("failed to open chunk: %w", err)
	}
	defer file.Close()

	// Create zstd decoder, bounded to the 8 MiB window CargoShip writes: by
	// default a decoder accepts a 512 MiB window, and allocates whatever
	// window a frame declares before decoding it, so a corrupt or crafted
	// chunk could make it allocate 512 MiB (cargoship#2303).
	decoder, err := zstd.NewReader(file, zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderMaxMemory(8<<20))
	if err != nil {
		return "", fmt.Errorf("failed to create zstd decoder: %w", err)
	}
	defer decoder.Close()

	// Create tar reader
	tarReader := tar.NewReader(decoder)

	// Search for target file in tar archive
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			return "", fmt.Errorf("file not found in chunk: %s", targetFile)
		}
		if err != nil {
			return "", fmt.Errorf("failed to read tar header: %w", err)
		}

		// Check if this is the file we're looking for
		if header.Name != targetFile {
			continue
		}

		// A member of another size than the manifest records holds other
		// bytes: the file changed while it was uploaded, or the chunk is
		// corrupt. Refuse it rather than write it.
		if header.Size != size {
			return "", fmt.Errorf("%s: the archive holds %d bytes, but the manifest records %d",
				targetFile, header.Size, size)
		}

		// Found the file! Extract it
		fmt.Printf("✓ Found file in chunk (size: %d bytes)\n", header.Size)
		fmt.Println("Extracting...")

		// Construct output path
		outputPath := filepath.Join(outputDir, filepath.Base(targetFile))

		// Create output file
		outFile, err := os.Create(outputPath) // #nosec G703 -- filepath.Base of the user-named target, joined under the user's output dir
		if err != nil {
			return "", fmt.Errorf("failed to create output file: %w", err)
		}
		defer outFile.Close()

		// Copy file content from tar to output file
		bytesWritten, err := io.Copy(outFile, tarReader)
		if err != nil {
			return "", fmt.Errorf("failed to write file: %w", err)
		}

		fmt.Printf("✓ Wrote %d bytes\n", bytesWritten)

		// Set file permissions from tar header
		if err := outFile.Chmod(header.FileInfo().Mode()); err != nil {
			// Non-fatal: log warning but continue
			fmt.Printf("Warning: failed to set permissions: %v\n", err)
		}

		return outputPath, nil
	}
}

// isPrintable checks if bytes are printable ASCII/UTF-8
func isPrintable(data []byte) bool {
	for _, b := range data {
		if b < 32 && b != '\n' && b != '\r' && b != '\t' {
			return false
		}
	}
	return true
}

// min returns the minimum of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
