package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jung-kurt/gofpdf"
	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
)

var ErrStop = fmt.Errorf("stop walking")

type Config struct {
	RootDirs            []string          `json:"root_dirs"`
	OutputPDF           string            `json:"output_pdf"`
	JoinPDFs            []string          `json:"join_pdfs"`
	MaxPages            int               `json:"max_pages"`
	FontFamily          string            `json:"font_family"`
	FontSize            float64           `json:"font_size"`
	Extensions          []string          `json:"extensions"`
	CacheFile           string            `json:"cache_file"`
	ExcludeDirs         []string          `json:"exclude_dirs"`
	ExcludeFileSuffixes []string          `json:"exclude_file_suffixes"`
	Replace             map[string]string `json:"replace"`
}

// Cache stores visited files
type Cache struct {
	Roots map[string]RootCache `json:"roots"`
}

type RootCache struct {
	VisitedFiles map[string]time.Time `json:"visited_files"`
}

var (
	opts struct {
		DryRun bool
	}
)

func main() {
	flag.BoolVar(&opts.DryRun, "dry-run", false, "perform a dry run without generating the PDF")

	flag.Parse()

	logger := slog.New(slog.NewTextHandler(
		os.Stdout,
		&slog.HandlerOptions{
			Level: slog.LevelInfo,
		},
	))
	slog.SetDefault(logger)

	config := loadConfig("config.json")

	cache := loadCache(config.CacheFile)

	pdf := gofpdf.New("P", "mm", "A4", "")
	pdf.AddPage()
	pdf.SetFont(config.FontFamily, "", config.FontSize)

	for _, rootDir := range config.RootDirs {
		rootCache, exists := cache.Roots[rootDir]
		if !exists {
			rootCache = RootCache{
				VisitedFiles: make(map[string]time.Time),
			}
		}

		defer func() {
			cache.Roots[rootDir] = rootCache
		}()

		err := filepath.WalkDir(
			rootDir,
			func(
				path string,
				d fs.DirEntry,
				err error,
			) error {
				if err != nil {
					return err
				}

				if d.IsDir() && slices.Contains(config.ExcludeDirs, d.Name()) {
					return filepath.SkipDir
				}

				relPath, err := filepath.Rel(rootDir, path)
				if err != nil {
					return fmt.Errorf("get relative path: %w", err)
				}

				if _, visited := rootCache.VisitedFiles[relPath]; visited {
					slog.Debug("skipping cached file", "path", path)
					return nil
				}

				if d.IsDir() {
					return nil
				}

				if !hasValidExtension(path, config.Extensions) {
					slog.Debug("skipping unsupported file", "path", path)
					return nil
				}

				if hasSuffix(path, config.ExcludeFileSuffixes) {
					slog.Debug("skipping file", "path", path)
					return nil
				}

				if err := addFileToPDF(
					pdf,
					path,
					config.FontFamily,
					config.FontSize,
					config.Replace,
				); err != nil {
					slog.Error("failed to add file to PDF", "path", path, "error", err)
					return nil
				}

				rootCache.VisitedFiles[relPath] = time.Now().UTC()

				slog.Info("added file to PDF",
					"path", path,
					"total_pages", pdf.PageCount(),
				)

				if pdf.PageCount() >= config.MaxPages {
					slog.Warn("maximum page limit reached", "max_pages", config.MaxPages)
					return ErrStop
				}

				return nil
			},
		)
		if err != nil {
			if errors.Is(err, ErrStop) {
				break
			}

			slog.Error("walk directory", "error", err)
			os.Exit(1)
		}
	}

	if opts.DryRun {
		slog.Info("dry run completed, no PDF generated")

		return
	}

	saveCache(config.CacheFile, cache)

	if err := pdf.OutputFileAndClose(config.OutputPDF); err != nil {
		slog.Error("failed to save PDF", "output", config.OutputPDF, "error", err)
		os.Exit(1)
	}

	if len(config.JoinPDFs) > 0 {
		slog.Info("joining additional PDFs", "count", len(config.JoinPDFs))

		if err := joinPDFs(config.OutputPDF, config.JoinPDFs); err != nil {
			slog.Error("join PDFs", "error", err)
			os.Exit(1)
		}
	}

	slog.Info("PDF generated successfully",
		"output", config.OutputPDF,
	)
}

func addFileToPDF(
	pdf *gofpdf.Fpdf,
	path string,
	fontFamily string,
	fontSize float64,
	replace map[string]string,
) error {
	// Add separator
	pdf.SetFont(fontFamily, "", fontSize-1)
	pdf.MultiCell(0, 4, strings.Repeat("-", 80), "", "", false)
	pdf.Ln(1)

	// Read file content
	contentBytes, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	content := string(contentBytes)
	for oldImport, newImport := range replace {
		content = strings.ReplaceAll(content, oldImport, newImport)
	}

	// Add content
	pdf.SetFont(fontFamily, "", fontSize)
	scanner := bufio.NewScanner(strings.NewReader(string(content)))

	for scanner.Scan() {
		line := scanner.Text()
		// Replace tabs with spaces
		line = strings.ReplaceAll(line, "\t", "    ")

		// Add line number and content
		pdf.MultiCell(0, 4, line, "", "", false)
	}

	if err := scanner.Err(); err != nil {
		return err
	}

	pdf.Ln(5) // Add spacing after file

	return nil
}

func loadConfig(filename string) Config {
	// Default configuration
	config := Config{
		RootDirs:    []string{"./"},
		OutputPDF:   "source_code.pdf",
		MaxPages:    100,
		FontFamily:  "Courier",
		FontSize:    8,
		Extensions:  []string{".go", ".py", ".js", ".java", ".c", ".cpp", ".h", ".cs", ".rb", ".php"},
		CacheFile:   "visited_files.json",
		ExcludeDirs: []string{"node_modules", ".git", "vendor", "build", "dist"},
	}

	// Try to load from file
	data, err := os.ReadFile(filename)
	if err != nil {
		// Create default config file
		saveConfigExample(filename, config)
		slog.Info("created default config file", "filename", filename)
		return config
	}

	err = json.Unmarshal(data, &config)
	if err != nil {
		slog.Warn("failed to parse config, using defaults", "filename", filename, "error", err)
	}

	slog.Info("loaded configuration", "filename", filename)
	return config
}

func saveConfigExample(filename string, config Config) {
	data, _ := json.MarshalIndent(config, "", "  ")
	os.WriteFile(filename, data, 0o644)
}

func loadCache(filename string) Cache {
	cache := Cache{
		Roots: map[string]RootCache{},
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		slog.Info("no existing cache file found, starting fresh", "filename", filename)
		return cache
	}

	err = json.Unmarshal(data, &cache)
	if err != nil {
		slog.Warn("failed to parse cache file", "filename", filename, "error", err)
		return cache
	}

	slog.Info("loaded cache", "filename", filename)
	return cache
}

func saveCache(filename string, cache Cache) {
	data, _ := json.MarshalIndent(cache, "", "  ")
	err := os.WriteFile(filename, data, 0o644)
	if err != nil {
		slog.Error("failed to save cache", "filename", filename, "error", err)
	} else {
		slog.Info("saved cache", "filename", filename)
	}
}

func hasValidExtension(path string, extensions []string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	for _, validExt := range extensions {
		if ext == strings.ToLower(validExt) {
			return true
		}
	}
	return false
}

func hasSuffix(path string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}

	return false
}

func joinPDFs(mainPDF string, additionalPDFs []string) error {
	// Create temp file for the merged result
	tempFile := mainPDF + ".tmp"

	// Build list of all PDFs to merge (main PDF first, then additional ones)
	allPDFs := append([]string{mainPDF}, additionalPDFs...)

	// Verify all PDFs exist
	for _, pdfPath := range allPDFs {
		if _, err := os.Stat(pdfPath); os.IsNotExist(err) {
			return fmt.Errorf("PDF file not found: %s", pdfPath)
		}
	}

	// Merge PDFs using pdfcpu
	err := pdfapi.MergeCreateFile(allPDFs, tempFile, false, nil)
	if err != nil {
		return fmt.Errorf("failed to merge PDFs: %w", err)
	}

	// Replace original with merged version
	err = os.Remove(mainPDF)
	if err != nil {
		os.Remove(tempFile)
		return fmt.Errorf("failed to remove original PDF: %w", err)
	}

	err = os.Rename(tempFile, mainPDF)
	if err != nil {
		return fmt.Errorf("failed to rename merged PDF: %w", err)
	}

	slog.Info("successfully joined PDFs", "main", mainPDF, "additional", len(additionalPDFs))
	return nil
}
