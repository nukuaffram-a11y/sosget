package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/AlecAivazis/survey/v2"
	"github.com/lucasmlousada-scality/sosget/internal/config"
	"github.com/lucasmlousada-scality/sosget/internal/sftp"
	"github.com/lucasmlousada-scality/sosget/internal/ui"
)

// version is injected at build time via -ldflags "-X main.version=...".
// Defaults to "dev" for local builds.
var version = "dev"

func main() {
	// Detect headless download mode before the subcommand switch.
	for _, a := range os.Args[1:] {
		if a == "--customer" || strings.HasPrefix(a, "--customer=") {
			os.Exit(runHeadless())
		}
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "configure":
			// `sosget configure` stays available for headless/scripted setup.
			if err := config.Configure(); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--version", "-v", "version":
			fmt.Printf("sosget %s\n", version)
			return
		case "--help", "-h", "help":
			printUsage()
			return
		}
	}
	ui.Run(version)
}

func runHeadless() int {
	fs := flag.NewFlagSet("sosget", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: sosget --customer EMAIL_OR_USERNAME --token OTP [--out DIR]")
		fs.PrintDefaults()
	}
	customer := fs.String("customer", "", "customer email or SFTP username")
	token := fs.String("token", "", "6-digit OTP from your authenticator app")
	outDir := fs.String("out", "", "download directory (defaults to configured folder)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return 1
	}

	if *customer == "" {
		fmt.Fprintln(os.Stderr, "error: --customer is required")
		return 1
	}
	if *token == "" {
		fmt.Fprintln(os.Stderr, "error: --token is required")
		return 1
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading config: %v\nRun 'sosget configure' first.\n", err)
		return 1
	}

	destDir := *outDir
	if destDir == "" {
		destDir = cfg.DownloadDir
	}
	if destDir == "" {
		fmt.Fprintln(os.Stderr, "error: no download directory set; use --out or run 'sosget configure'")
		return 1
	}

	fmt.Printf("Connecting to %s...\n", config.SFTPHost)
	client, err := sftp.Connect(sftp.Config{
		Host:        config.SFTPHost,
		Port:        config.SFTPPort,
		Username:    cfg.SFTPUser,
		Password:    cfg.SFTPPass,
		OTPCode:     *token,
		TwoFADevice: cfg.TwoFADevice,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "connection failed: %v\n", err)
		return 1
	}
	defer client.Close()

	var username string
	if !strings.Contains(*customer, "@") {
		username = *customer
		fmt.Printf("Username: %s\n", username)
	} else {
		fmt.Printf("Searching for folder matching %s...\n", *customer)
		candidates, err := client.FindCustomerFolders(config.SFTPBasePath, *customer)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error scanning folders: %v\n", err)
			return 1
		}
		if len(candidates) == 0 {
			fmt.Fprintf(os.Stderr, "no folder found matching %s\n", *customer)
			return 1
		}
		username = candidates[0]
		if len(candidates) > 1 {
			fmt.Printf("Multiple matches - using best: %s (others: %s)\n",
				username, strings.Join(candidates[1:], ", "))
		}
	}

	remotePath := sftp.CustomerPathForUser(config.SFTPBasePath, username)
	fmt.Printf("Listing %s...\n", remotePath)

	files, err := client.ListFiles(remotePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error listing files: %v\n", err)
		return 1
	}
	if len(files) == 0 {
		fmt.Println("No files found.")
		return 0
	}

	// Build display labels (used both for printing and as survey keys).
	labels := make([]string, len(files))
	for i, f := range files {
		labels[i] = fmt.Sprintf("%-60s  %s  %s",
			f.Name, formatBytes(f.Size), f.ModTime.Format("2006-01-02 15:04"))
	}

	var selectedLabels []string
	if err := survey.AskOne(&survey.MultiSelect{
		Message: fmt.Sprintf("Select files to download (↑↓ move, space toggle, enter confirm) [→ dir: %s]:", destDir),
		Options: labels,
	}, &selectedLabels); err != nil {
		fmt.Fprintln(os.Stderr, "cancelled")
		return 1
	}
	if len(selectedLabels) == 0 {
		fmt.Println("Nothing selected.")
		return 0
	}

	// Map selected labels back to FileEntry via the parallel labels slice.
	labelToFile := make(map[string]sftp.FileEntry, len(files))
	for i, f := range files {
		labelToFile[labels[i]] = f
	}
	toDownload := make([]sftp.FileEntry, 0, len(selectedLabels))
	for _, lbl := range selectedLabels {
		toDownload = append(toDownload, labelToFile[lbl])
	}

	fmt.Printf("\nDownloading %d file(s) to %s...\n", len(toDownload), destDir)
	ctx := context.Background()
	for i, f := range toDownload {
		fmt.Printf("[%d/%d] %s ... ", i+1, len(toDownload), f.Name)
		if err := client.Download(ctx, f, destDir, nil); err != nil {
			fmt.Fprintf(os.Stderr, "FAILED: %v\n", err)
			return 1
		}
		fmt.Println("done")
	}
	fmt.Printf("Done - %d file(s) saved to %s\n", len(toDownload), destDir)
	return 0
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%dB", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func printUsage() {
	fmt.Print(`sosget - SOS Report Fetcher

Usage:
  sosget                                         Launch the graphical interface
  sosget --customer EMAIL --token OTP            Download all files for a customer (headless)
  sosget --customer EMAIL --token OTP --out DIR  Download to a specific directory
  sosget configure                               Configure credentials (headless/scripted)
  sosget --version                               Print version and exit
  sosget --help                                  Show this help
`)
}
