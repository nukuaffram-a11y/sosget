package ui

import (
	"context"
	"fmt"
	"image/color"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"github.com/lucasmlousada-scality/sosget/internal/config"
	"github.com/lucasmlousada-scality/sosget/internal/sftp"
)

// Status colors for visual feedback.
var (
	colorInfo    = color.NRGBA{R: 0x60, G: 0x60, B: 0x60, A: 0xff} // neutral grey
	colorLoading = color.NRGBA{R: 0x1e, G: 0x88, B: 0xe5, A: 0xff} // blue
	colorSuccess = color.NRGBA{R: 0x2e, G: 0x7d, B: 0x32, A: 0xff} // green
	colorError   = color.NRGBA{R: 0xc6, G: 0x28, B: 0x28, A: 0xff} // red
)

type sosApp struct {
	win           fyne.Window
	cfg           *config.Config
	sftpClient    *sftp.Client
	selectedFiles []sftp.FileEntry

	lookupEntry    *widget.Entry
	otpEntry       *widget.Entry
	status         *canvas.Text
	progress       *widget.ProgressBar
	downloadDirLbl *widget.Label
	fileList       *fyne.Container
	downloadBtn    *widget.Button
	cancelBtn      *widget.Button
	connectBtn     *widget.Button
	browseBtn      *widget.Button

	cancelDownload context.CancelFunc
}

func Run(version string) {
	a := app.New()
	sa := &sosApp{}
	sa.win = a.NewWindow("sosget " + version + " - SOS Report Fetcher")
	sa.win.Resize(fyne.NewSize(740, 580))
	sa.win.SetMaster()

	sa.cfg, _ = config.Load()
	sa.win.SetContent(sa.buildUI())

	if sa.cfg == nil {
		// First run: open settings right away
		sa.openSettings()
	}

	sa.win.ShowAndRun()
}

func (sa *sosApp) buildUI() fyne.CanvasObject {
	sa.lookupEntry = widget.NewEntry()
	sa.lookupEntry.SetPlaceHolder("jane.doe or jane@company.com")

	sa.otpEntry = widget.NewPasswordEntry()
	sa.otpEntry.SetPlaceHolder("6-digit code from your authenticator app")
	// Browse folders needs a live SFTP session, which needs an OTP; keep the
	// button greyed out until a code is entered (or a session is already open).
	sa.otpEntry.OnChanged = func(string) { sa.updateBrowseState() }

	sa.status = canvas.NewText("Enter your OTP code, then click Connect. Leave the folder blank to browse all customers.", colorInfo)
	sa.status.TextSize = 13

	sa.downloadDirLbl = widget.NewLabel(sa.downloadDirText())
	sa.downloadDirLbl.Wrapping = fyne.TextTruncate

	sa.fileList = container.NewVBox()
	scroll := container.NewVScroll(sa.fileList)
	scroll.SetMinSize(fyne.NewSize(0, 300))

	sa.connectBtn = widget.NewButton("Connect", sa.onConnect)
	sa.browseBtn = widget.NewButton("📁 Browse folders", sa.onBrowse)
	sa.updateBrowseState() // greyed out until an OTP code is entered
	settingsBtn := widget.NewButton("⚙ Settings", sa.openSettings)

	sa.downloadBtn = widget.NewButton("Download Selected", sa.onDownload)
	sa.downloadBtn.Disable()

	sa.cancelBtn = widget.NewButton("Cancel", sa.onCancel)
	sa.cancelBtn.Hide()

	sa.progress = widget.NewProgressBar()
	sa.progress.Hide()

	otpItem := widget.NewFormItem("OTP code", sa.otpEntry)
	otpItem.HintText = "Required for both username/mail and browse folder"

	form := widget.NewForm(
		otpItem,
		widget.NewFormItem("Email / username (optional)", container.NewBorder(nil, nil, nil, sa.browseBtn, sa.lookupEntry)),
	)

	header := container.NewVBox(
		form,
		container.NewHBox(sa.connectBtn, settingsBtn),
		widget.NewSeparator(),
		widget.NewLabelWithStyle("Files (newest first):", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
	)

	footer := container.NewVBox(
		widget.NewSeparator(),
		sa.status,
		sa.progress,
		container.NewHBox(sa.downloadBtn, sa.cancelBtn, sa.downloadDirLbl),
	)

	return container.NewBorder(header, footer, nil, nil, scroll)
}

func (sa *sosApp) onConnect() {
	input := strings.TrimSpace(sa.lookupEntry.Text)
	otp := sa.otpEntry.Text

	if otp == "" {
		sa.setError("Please enter your OTP code.")
		return
	}
	if sa.cfg == nil {
		sa.setError("Not configured - click ⚙ Settings first.")
		return
	}

	sa.connectBtn.Disable()
	sa.setLoading("Connecting to " + config.SFTPHost + "...")
	// OTP codes are single-use; clear the field so a stale code is not reused.
	sa.otpEntry.SetText("")
	sa.fileList.Objects = nil
	sa.fileList.Refresh()
	sa.selectedFiles = nil
	sa.downloadBtn.Disable()
	sa.downloadBtn.SetText("Download Selected")

	go func() {
		defer fyne.Do(func() {
			sa.connectBtn.Enable()
			// If the OTP was accepted (session open) but resolving the
			// Email/username folder failed, keep Browse folders available so
			// the engineer can search for the right folder manually.
			sa.updateBrowseState()
		})

		if err := sa.establishConnection(otp); err != nil {
			sa.setError("Connection failed: " + err.Error())
			return
		}

		// No hint typed: go straight to the folder browser.
		if input == "" {
			sa.openFolderPicker("")
			return
		}

		// Email typed: fuzzy-search chroot-* folders.
		if strings.Contains(input, "@") {
			sa.setLoading("Searching for customer folder...")
			candidates, err := sa.sftpClient.FindCustomerFolders(config.SFTPBasePath, input)
			if err != nil {
				sa.setError("Error scanning folders: " + err.Error())
				return
			}
			// No match: fall back to the browser so the search isn't a dead end.
			if len(candidates) == 0 {
				sa.openFolderPicker("No match for " + input + ".")
				return
			}

			username := candidates[0]
			if len(candidates) > 1 {
				ch := make(chan string, 1)
				fyne.Do(func() {
					radio := widget.NewRadioGroup(candidates, nil)
					radio.SetSelected(candidates[0])
					d := dialog.NewCustomConfirm(
						"Multiple folders found - pick one",
						"Select", "Cancel",
						radio,
						func(ok bool) {
							if ok && radio.Selected != "" {
								ch <- radio.Selected
							} else {
								ch <- ""
							}
						}, sa.win)
					d.Show()
				})
				username = <-ch
				if username == "" {
					sa.setError("Cancelled.")
					return
				}
			}

			if err := sa.populateFiles(username); err != nil {
				sa.openFolderPicker("Could not open " + username + ".")
			}
			return
		}

		// Plain username typed: try it directly, fall back to browsing if the
		// folder does not exist.
		if err := sa.populateFiles(input); err != nil {
			sa.openFolderPicker("Folder \"" + input + "\" not found.")
		}
	}()
}

// populateFiles lists the files for a resolved username and rebuilds the file
// checklist. It is shared by the Connect flow and the Browse-folders picker.
// It must be called from a goroutine (it performs blocking SFTP I/O). It returns
// a non-nil error when the folder could not be listed (e.g. it does not exist),
// so callers can fall back to browsing; an existing-but-empty folder is not an
// error.
func (sa *sosApp) populateFiles(username string) error {
	if sa.sftpClient == nil {
		sa.setError("Not connected.")
		return fmt.Errorf("not connected")
	}

	// Reset any prior selection/listing.
	sa.selectedFiles = nil
	fyne.Do(func() {
		sa.fileList.Objects = nil
		sa.fileList.Refresh()
		sa.downloadBtn.SetText("Download Selected")
		sa.downloadBtn.Disable()
	})

	remotePath := sftp.CustomerPathForUser(config.SFTPBasePath, username)
	sa.setLoading("Listing files at " + remotePath + "...")

	files, err := sa.sftpClient.ListFiles(remotePath)
	if err != nil {
		sa.setError("Error listing files: " + err.Error())
		return err
	}
	if len(files) == 0 {
		sa.setError("No files found at " + remotePath)
		return nil
	}

	fyne.Do(func() {
		sa.fileList.Objects = nil
		for _, f := range files {
			label := fmt.Sprintf("%-60s  %8s  %s", f.Name, formatSize(f.Size), formatAge(f.ModTime))
			check := widget.NewCheck(label, func(checked bool) {
				if checked {
					sa.selectedFiles = append(sa.selectedFiles, f)
				} else {
					n := sa.selectedFiles[:0]
					for _, s := range sa.selectedFiles {
						if s.Path != f.Path {
							n = append(n, s)
						}
					}
					sa.selectedFiles = n
				}
				count := len(sa.selectedFiles)
				if count > 0 {
					sa.downloadBtn.SetText(fmt.Sprintf("Download Selected (%d)", count))
					sa.downloadBtn.Enable()
				} else {
					sa.downloadBtn.SetText("Download Selected")
					sa.downloadBtn.Disable()
				}
			})
			sa.fileList.Add(check)
		}
		sa.fileList.Refresh()
	})
	sa.setSuccess(fmt.Sprintf("%d file(s) found - select and click Download.", len(files)))
	return nil
}

// establishConnection opens a new SFTP session using the given OTP code and
// stores it on sa. Any existing session is closed first. Must be called from a
// goroutine. On success sa.sftpClient is set; the OTP field is cleared because
// codes are single-use.
func (sa *sosApp) establishConnection(otp string) error {
	if sa.sftpClient != nil {
		sa.sftpClient.Close()
		sa.sftpClient = nil
	}
	client, err := sftp.Connect(sftp.Config{
		Host:        config.SFTPHost,
		Port:        config.SFTPPort,
		Username:    sa.cfg.SFTPUser,
		Password:    sa.cfg.SFTPPass,
		OTPCode:     otp,
		TwoFADevice: sa.cfg.TwoFADevice,
	})
	if err != nil {
		return err
	}
	sa.sftpClient = client
	fyne.Do(func() { sa.otpEntry.SetText("") })
	return nil
}

// onBrowse lets the engineer search the full list of customer folders on the
// server when they are unsure of the exact folder name. It reuses the current
// SFTP session if one is open; otherwise it connects first (which needs an OTP
// code). The chosen folder is then listed like a normal Connect.
func (sa *sosApp) onBrowse() {
	if sa.cfg == nil {
		sa.setError("Not configured - click ⚙ Settings first.")
		return
	}

	// If not yet connected, we need an OTP to open a session.
	needConnect := sa.sftpClient == nil
	otp := strings.TrimSpace(sa.otpEntry.Text)
	if needConnect && otp == "" {
		sa.setError("Enter your OTP code first - it's needed to connect before browsing.")
		return
	}

	sa.connectBtn.Disable()
	sa.browseBtn.Disable()

	go func() {
		defer fyne.Do(func() {
			sa.connectBtn.Enable()
			sa.updateBrowseState()
		})

		if needConnect {
			sa.setLoading("Connecting to " + config.SFTPHost + "...")
			if err := sa.establishConnection(otp); err != nil {
				sa.setError("Connection failed: " + err.Error())
				return
			}
		}

		sa.openFolderPicker("")
	}()
}

// openFolderPicker loads the full customer-folder list from the open session
// and shows the searchable picker. Must run in a goroutine and assumes a
// session is already open. An optional note is prefixed to the status line
// (used when Connect falls back to browsing).
func (sa *sosApp) openFolderPicker(note string) {
	sa.setLoading("Loading customer folders...")
	folders, err := sa.sftpClient.ListCustomerFolders(config.SFTPBasePath)
	if err != nil {
		sa.setError("Error listing folders: " + err.Error())
		return
	}
	if len(folders) == 0 {
		sa.setError("No customer folders found under " + config.SFTPBasePath)
		return
	}

	msg := fmt.Sprintf("%d customer folder(s) - search and pick one.", len(folders))
	if note != "" {
		msg = note + " " + msg
	}
	sa.setSuccess(msg)
	sa.showFolderPicker(folders)
}

// showFolderPicker presents a searchable, scrollable list of customer folders.
// Typing in the search box filters the list live (token-aware, case-insensitive).
// Selecting a folder and clicking Select fills the lookup field and lists its
// files.
func (sa *sosApp) showFolderPicker(folders []string) {
	fyne.Do(func() {
		filtered := sftp.FilterFolders(folders, "")
		var selected string

		list := widget.NewList(
			func() int { return len(filtered) },
			func() fyne.CanvasObject { return widget.NewLabel("template") },
			func(i widget.ListItemID, o fyne.CanvasObject) {
				if i >= 0 && i < len(filtered) {
					o.(*widget.Label).SetText(filtered[i])
				}
			},
		)

		search := widget.NewEntry()
		search.SetPlaceHolder("Type to search folders (e.g. jane sodexo)…")

		countLbl := widget.NewLabel(fmt.Sprintf("%d folder(s)", len(filtered)))

		selectAndList := func() {
			if selected == "" {
				return
			}
			sa.lookupEntry.SetText(selected)
			go sa.populateFiles(selected)
		}

		list.OnSelected = func(id widget.ListItemID) {
			if id >= 0 && id < len(filtered) {
				selected = filtered[id]
			}
		}

		search.OnChanged = func(q string) {
			filtered = sftp.FilterFolders(folders, q)
			selected = ""
			list.UnselectAll()
			list.Refresh()
			countLbl.SetText(fmt.Sprintf("%d folder(s)", len(filtered)))
		}

		top := container.NewVBox(search, countLbl)
		content := container.NewBorder(top, nil, nil, nil, list)

		d := dialog.NewCustomConfirm(
			"Browse customer folders", "Select", "Cancel",
			content,
			func(ok bool) {
				if ok {
					selectAndList()
				}
			}, sa.win)
		d.Resize(fyne.NewSize(560, 560))
		d.Show()
	})
}

// maxConcurrentDownloads caps how many files transfer in parallel.
const maxConcurrentDownloads = 3

func (sa *sosApp) onDownload() {
	if sa.sftpClient == nil || len(sa.selectedFiles) == 0 {
		return
	}
	files := make([]sftp.FileEntry, len(sa.selectedFiles))
	copy(files, sa.selectedFiles)

	doDownload := func(destDir string) {
		ctx, cancel := context.WithCancel(context.Background())
		sa.cancelDownload = cancel

		// Total bytes across all selected files, for the aggregate progress bar.
		var totalBytes int64
		for _, f := range files {
			totalBytes += f.Size
		}

		// Per-file byte counters, summed for overall progress.
		progressByFile := make([]int64, len(files))
		var mu sync.Mutex

		refreshProgress := func() {
			mu.Lock()
			var sum int64
			for _, v := range progressByFile {
				sum += v
			}
			mu.Unlock()
			if totalBytes > 0 {
				fyne.Do(func() { sa.progress.SetValue(float64(sum) / float64(totalBytes)) })
			}
		}

		fyne.Do(func() {
			sa.downloadBtn.Disable()
			sa.connectBtn.Disable()
			sa.cancelBtn.Show()
			sa.progress.SetValue(0)
			sa.progress.Show()
		})

		go func() {
			defer fyne.Do(func() {
				sa.downloadBtn.Enable()
				sa.connectBtn.Enable()
				sa.cancelBtn.Hide()
				sa.progress.Hide()
			})
			defer cancel()

			sem := make(chan struct{}, maxConcurrentDownloads)
			var wg sync.WaitGroup
			var firstErr error
			var errMu sync.Mutex

			for i := range files {
				// Stop launching new transfers if cancelled or one already failed.
				if ctx.Err() != nil {
					break
				}
				wg.Add(1)
				sem <- struct{}{}
				go func(idx int, f sftp.FileEntry) {
					defer wg.Done()
					defer func() { <-sem }()

					progress := func(written, total int64) {
						mu.Lock()
						progressByFile[idx] = written
						mu.Unlock()
						refreshProgress()
					}
					sa.setLoading(fmt.Sprintf("Downloading %s...", f.Name))
					if err := sa.sftpClient.Download(ctx, f, destDir, progress); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
						cancel() // stop the other transfers
					}
				}(i, files[i])
			}

			wg.Wait()

			switch {
			case ctx.Err() != nil && firstErr == nil:
				sa.setError("Download cancelled.")
			case firstErr != nil:
				if ctx.Err() != nil {
					sa.setError("Download cancelled.")
				} else {
					sa.setError("Error: " + firstErr.Error())
				}
			default:
				sa.setSuccess(fmt.Sprintf("Done - %d file(s) saved to %s", len(files), destDir))
			}
		}()
	}

	if sa.cfg != nil && sa.cfg.DownloadDir != "" {
		doDownload(sa.cfg.DownloadDir)
	} else {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil || uri == nil {
				return
			}
			doDownload(uri.Path())
		}, sa.win)
	}
}

func (sa *sosApp) onCancel() {
	if sa.cancelDownload != nil {
		sa.setLoading("Cancelling...")
		sa.cancelDownload()
	}
}

func (sa *sosApp) openSettings() {
	userEntry := widget.NewEntry()
	userEntry.SetPlaceHolder("your.username")

	passEntry := widget.NewPasswordEntry()
	passEntry.SetPlaceHolder("leave blank to keep existing")

	dirEntry := widget.NewEntry()
	dirEntry.SetPlaceHolder("/Users/you/Downloads")

	if sa.cfg != nil {
		userEntry.SetText(sa.cfg.SFTPUser)
		dirEntry.SetText(sa.cfg.DownloadDir)
	}

	browseBtn := widget.NewButton("Browse…", func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if err == nil && uri != nil {
				dirEntry.SetText(uri.Path())
			}
		}, sa.win)
	})

	dirRow := container.NewBorder(nil, nil, nil, browseBtn, dirEntry)

	twoFASelect := widget.NewSelect(config.TwoFADevices, nil)
	if sa.cfg != nil && sa.cfg.TwoFADevice != "" {
		twoFASelect.SetSelected(sa.cfg.TwoFADevice)
	} else {
		twoFASelect.SetSelected(config.TwoFADevices[0])
	}

	items := []*widget.FormItem{
		{Text: "SFTP Username", Widget: userEntry, HintText: "Your Scality SSO username"},
		{Text: "SFTP Password", Widget: passEntry, HintText: "Stored in OS keychain"},
		{Text: "Download folder", Widget: dirRow, HintText: "Where files are saved"},
		{Text: "2FA method", Widget: twoFASelect, HintText: "Device used for authentication"},
	}

	dialog.ShowForm("Settings", "Save", "Cancel", items, func(ok bool) {
		if !ok {
			return
		}
		if userEntry.Text == "" {
			dialog.ShowError(fmt.Errorf("username cannot be empty"), sa.win)
			return
		}
		if err := config.SaveAll(userEntry.Text, passEntry.Text, dirEntry.Text, twoFASelect.Selected); err != nil {
			dialog.ShowError(err, sa.win)
			return
		}
		sa.cfg, _ = config.Load()
		sa.downloadDirLbl.SetText(sa.downloadDirText())
		sa.setSuccess("Settings saved.")
	}, sa.win)
}

// setStatusColor updates the status text and its color, safe from any goroutine.
func (sa *sosApp) setStatusColor(msg string, c color.Color) {
	fyne.Do(func() {
		sa.status.Text = msg
		sa.status.Color = c
		sa.status.Refresh()
	})
}

func (sa *sosApp) setStatus(msg string)  { sa.setStatusColor(msg, colorInfo) }
func (sa *sosApp) setLoading(msg string) { sa.setStatusColor(msg, colorLoading) }
func (sa *sosApp) setSuccess(msg string) { sa.setStatusColor(msg, colorSuccess) }
func (sa *sosApp) setError(msg string)   { sa.setStatusColor(msg, colorError) }

// updateBrowseState greys out the Browse-folders button until browsing is
// actually possible: either an OTP code has been entered (so a session can be
// opened) or a session is already open. Must run on the UI goroutine.
func (sa *sosApp) updateBrowseState() {
	if sa.browseBtn == nil {
		return
	}
	if strings.TrimSpace(sa.otpEntry.Text) != "" || sa.sftpClient != nil {
		sa.browseBtn.Enable()
	} else {
		sa.browseBtn.Disable()
	}
}

func (sa *sosApp) downloadDirText() string {
	if sa.cfg != nil && sa.cfg.DownloadDir != "" {
		return "→ " + sa.cfg.DownloadDir
	}
	return "→ (no folder set)"
}

func formatSize(b int64) string {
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

func formatAge(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02 15:04")
	}
}
