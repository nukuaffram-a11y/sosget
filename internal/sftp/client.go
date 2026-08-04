package sftp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/term"
)

type Config struct {
	Host        string
	Port        int
	Username    string
	Password    string
	BasePath    string
	OTPCode     string // pre-captured from GUI; if empty, prompts terminal
	TwoFADevice string // e.g. "Google Authenticator", "OneLogin Protect"
}

type FileEntry struct {
	Name    string
	Path    string
	Size    int64
	ModTime time.Time
	IsDir   bool
}

type Client struct {
	sftpClient *sftp.Client
	sshClient  *ssh.Client
}

func Connect(cfg Config) (*Client, error) {
	storedPass := cfg.Password

	authMethods := []ssh.AuthMethod{
		ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			if instruction != "" {
				fmt.Println(instruction)
			}
			answers := make([]string, len(questions))
			for i, q := range questions {
				lq := strings.ToLower(q)
				switch {
				case containsAny(lq, "password", "passwd"):
					if storedPass != "" {
						answers[i] = storedPass
						continue
					}
				case isDeviceChooser(lq):
					// Scality SFTP 2FA presents a device-selection round
					// ("0: Google Authenticator", "1: OneLogin Protect", ...)
					// before the actual token prompt. Pick the configured device.
					answers[i] = deviceIndex(q, cfg.TwoFADevice)
					continue
				default:
					// The token / one-time-code prompt.
					if cfg.OTPCode != "" {
						answers[i] = cfg.OTPCode
						continue
					}
				}
				// CLI fallback: prompt on terminal (no stored secret available).
				fmt.Print(q)
				b, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Println()
				if err != nil {
					return nil, err
				}
				answers[i] = string(b)
			}
			return answers, nil
		}),
	}

	// Also try password auth as first method if we have a stored password.
	if storedPass != "" {
		authMethods = append([]ssh.AuthMethod{ssh.Password(storedPass)}, authMethods...)
	}

	hostKeyCB, err := knownHostsCallback()
	if err != nil {
		return nil, fmt.Errorf("host key setup: %w", err)
	}

	sshCfg := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCB,
		Timeout:         30 * time.Second,
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	sshConn, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}

	sftpConn, err := sftp.NewClient(sshConn)
	if err != nil {
		sshConn.Close()
		return nil, fmt.Errorf("sftp init: %w", err)
	}

	return &Client{sftpClient: sftpConn, sshClient: sshConn}, nil
}

// knownHostsCallback returns an SSH host-key verifier backed by the user's
// ~/.ssh/known_hosts file. Unknown hosts are accepted on first use and their
// key recorded (trust-on-first-use); a key that later changes is rejected,
// which is what protects against man-in-the-middle attacks.
func knownHostsCallback() (ssh.HostKeyCallback, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	sosgetDir := filepath.Join(cfgDir, "sosget")
	if err := os.MkdirAll(sosgetDir, 0700); err != nil {
		return nil, err
	}
	khPath := filepath.Join(sosgetDir, "known_hosts")

	// Ensure the file exists so knownhosts.New can open it.
	f, err := os.OpenFile(khPath, os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()

	verify, err := knownhosts.New(khPath)
	if err != nil {
		return nil, err
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := verify(hostname, remote, key)
		if err == nil {
			return nil
		}
		// A KeyError with non-empty Want means the host is known but the key
		// differs - a genuine security concern, so reject.
		var keyErr *knownhosts.KeyError
		if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
			return fmt.Errorf("host key mismatch for %s - possible MITM; remove the old entry from %s if the server key legitimately changed", hostname, khPath)
		}
		// Otherwise the host is simply unknown: record it (TOFU).
		return appendKnownHost(khPath, hostname, key)
	}, nil
}

// appendKnownHost adds a host key line to the known_hosts file.
func appendKnownHost(khPath, hostname string, key ssh.PublicKey) error {
	f, err := os.OpenFile(khPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
	_, err = f.WriteString(line + "\n")
	return err
}

func (c *Client) Close() {
	c.sftpClient.Close()
	c.sshClient.Close()
}

// CustomerPathForUser builds the SFTP path for a known username.
func CustomerPathForUser(basePath, username string) string {
	return path.Join(basePath, "chroot-"+username, "home", username)
}

// FindCustomerFolders scans basePath for chroot-* directories that fuzzy-match
// the email's local part. Returns usernames (without "chroot-" prefix) sorted
// best-match first. Handles suffixes like ".ext" in atul.belwal.ext@sodexo.com
// matching the folder chroot-atul.belwal.
// FindCustomerFolders scans basePath for chroot-* directories that fuzzy-match
// the email. Returns usernames (without "chroot-" prefix) sorted best-match first.
//
// Scoring (highest wins):
//
//	5 - folder == localpart.domain_without_tld        (it@cloudedge.ch → it.cloudedge)
//	4 - folder == localpart exactly                   (jorge.casado.v@gmv.com → jorge.casado.v)
//	3 - localpart starts with folder name             (atul.belwal.ext → atul.belwal)
//	2 - folder tokens are a subsequence of email tokens (dici-list-opssysteme → dici.opssysteme)
//	1 - broad substring match
func (c *Client) FindCustomerFolders(basePath, email string) ([]string, error) {
	localPart := email
	var domainWithoutTLD string
	if i := strings.Index(email, "@"); i >= 0 {
		localPart = email[:i]
		domain := email[i+1:]
		// Strip TLD: "cloudedge.ch" → "cloudedge", "sodexo.com" → "sodexo"
		if j := strings.LastIndex(domain, "."); j >= 0 {
			domainWithoutTLD = strings.ToLower(domain[:j])
		} else {
			domainWithoutTLD = strings.ToLower(domain)
		}
	}
	needle := strings.ToLower(localPart)
	// combined: "it.cloudedge" from "it@cloudedge.ch"
	combined := needle
	if domainWithoutTLD != "" {
		combined = needle + "." + domainWithoutTLD
	}
	emailTokens := splitTokens(needle)

	entries, err := c.sftpClient.ReadDir(basePath)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", basePath, err)
	}

	type hit struct {
		username string
		score    int
	}
	var hits []hit

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw := strings.ToLower(e.Name())
		username := strings.TrimPrefix(raw, "chroot-")

		var score int
		switch {
		case username == combined:
			score = 5 // e.g. "it.cloudedge" for "it@cloudedge.ch"
		case username == needle:
			score = 4 // exact local-part match
		case strings.HasPrefix(needle, username+"."):
			score = 3 // local part has extra suffix: atul.belwal.ext → atul.belwal
		case tokenSubsequence(splitTokens(username), emailTokens):
			score = 2 // e.g. "dici.opssysteme" tokens ⊆ "dici-list-opssysteme" tokens
		case strings.HasPrefix(username, needle+"."):
			score = 2 // folder has extra suffix
		case strings.Contains(needle, username) || strings.Contains(username, needle):
			score = 1 // broad partial
		}
		if score > 0 {
			hits = append(hits, hit{username, score})
		}
	}

	sort.Slice(hits, func(i, j int) bool { return hits[i].score > hits[j].score })

	result := make([]string, len(hits))
	for i, h := range hits {
		result[i] = h.username
	}
	return result, nil
}

// ListCustomerFolders returns every customer username under basePath (the
// "chroot-" prefix stripped), sorted alphabetically. Unlike FindCustomerFolders
// it does no matching - it is meant to back a "Browse folders" picker where the
// engineer is not sure of the exact folder name and wants to search the full
// list interactively.
func (c *Client) ListCustomerFolders(basePath string) ([]string, error) {
	entries, err := c.sftpClient.ReadDir(basePath)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", basePath, err)
	}

	var folders []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "chroot-") {
			continue
		}
		folders = append(folders, strings.TrimPrefix(name, "chroot-"))
	}

	sort.Slice(folders, func(i, j int) bool {
		return strings.ToLower(folders[i]) < strings.ToLower(folders[j])
	})
	return folders, nil
}

// FilterFolders returns the subset of folders that match query. An empty query
// returns everything. Matching is case-insensitive and token-aware: the query
// is split on spaces, '-' and '.', and a folder matches when every query token
// is a substring of the folder name. This lets "jane sodexo" find
// "jane.doe.sodexo" without needing the exact ordering or separators.
func FilterFolders(folders []string, query string) []string {
	// Split the query on spaces, '-' and '.' into lowercase tokens.
	tokens := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return r == ' ' || r == '-' || r == '.'
	})
	if len(tokens) == 0 {
		out := make([]string, len(folders))
		copy(out, folders)
		return out
	}

	var out []string
	for _, f := range folders {
		lf := strings.ToLower(f)
		match := true
		for _, t := range tokens {
			if !strings.Contains(lf, t) {
				match = false
				break
			}
		}
		if match {
			out = append(out, f)
		}
	}
	return out
}

// splitTokens splits s on '-' and '.' into lowercase tokens.
func splitTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return r == '-' || r == '.'
	})
}

// tokenSubsequence reports whether every token in sub appears in seq in order.
func tokenSubsequence(sub, seq []string) bool {
	j := 0
	for _, s := range seq {
		if j < len(sub) && sub[j] == s {
			j++
		}
	}
	return j == len(sub)
}

// ListFiles returns all files (non-dirs) in dir, sorted newest first.
func (c *Client) ListFiles(dir string) ([]FileEntry, error) {
	entries, err := c.sftpClient.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var files []FileEntry
	for _, e := range entries {
		if e.IsDir() {
			// Also look one level deep for sosreport archives inside subdirs
			subEntries, err := c.sftpClient.ReadDir(path.Join(dir, e.Name()))
			if err == nil {
				for _, se := range subEntries {
					if !se.IsDir() {
						files = append(files, FileEntry{
							Name:    e.Name() + "/" + se.Name(),
							Path:    path.Join(dir, e.Name(), se.Name()),
							Size:    se.Size(),
							ModTime: se.ModTime(),
						})
					}
				}
			}
			continue
		}
		files = append(files, FileEntry{
			Name:    e.Name(),
			Path:    path.Join(dir, e.Name()),
			Size:    e.Size(),
			ModTime: e.ModTime(),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime.After(files[j].ModTime)
	})
	return files, nil
}

// Download copies a remote file to destDir. If progress is non-nil it is called
// roughly a few times per second with the bytes copied so far and the total
// expected. After copying it verifies the written size matches the expected
// size to catch truncated transfers.
//
// It uses (*sftp.File).WriteTo, which performs concurrent reads and is far
// faster than a plain io.Copy over SFTP. Progress is sampled from a separate
// goroutine so it never slows the transfer down. Cancelling ctx aborts the
// in-flight transfer by closing the remote file, and the partial local file is
// removed.
func (c *Client) Download(ctx context.Context, f FileEntry, destDir string, progress func(written, total int64)) error {
	remote, err := c.sftpClient.Open(f.Path)
	if err != nil {
		return err
	}
	defer remote.Close()

	localName := filepath.Join(destDir, filepath.Base(f.Name))
	local, err := os.Create(localName)
	if err != nil {
		return err
	}
	defer local.Close()

	done := make(chan struct{})

	// Watch for cancellation: closing the remote file makes WriteTo return.
	go func() {
		select {
		case <-ctx.Done():
			remote.Close()
		case <-done:
		}
	}()

	// Sample progress in the background by polling the local file size, so the
	// transfer itself runs at full speed via WriteTo's concurrent reads.
	if progress != nil && f.Size > 0 {
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					if fi, err := local.Stat(); err == nil {
						progress(fi.Size(), f.Size)
					}
				}
			}
		}()
	}

	// WriteTo uses the sftp client's concurrent request pipeline.
	written, err := remote.WriteTo(local)
	close(done)

	// If cancelled, clean up the partial file and report cancellation.
	if ctx.Err() != nil {
		local.Close()
		os.Remove(localName)
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("copy %s: %w", f.Name, err)
	}

	if progress != nil && f.Size > 0 {
		progress(written, f.Size) // final 100%
	}

	// Verify integrity: the written size must match what the server advertised.
	if f.Size > 0 && written != f.Size {
		return fmt.Errorf("size mismatch for %s: got %d bytes, expected %d (transfer may be truncated)", f.Name, written, f.Size)
	}
	return nil
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// isDeviceChooser reports whether a keyboard-interactive prompt is the Scality
// 2FA device-selection step (Google Authenticator vs OneLogin Protect, ...)
// rather than the password or token prompt.
func isDeviceChooser(lowerPrompt string) bool {
	return containsAny(lowerPrompt,
		"second factor devices found",
		"chose a device",
		"choose a device",
		"valid choices are among",
		"enter a number",
	)
}

// deviceIndex finds the menu index of deviceName inside a device-chooser prompt.
// Falls back to "0" if the device is not listed or deviceName is empty.
func deviceIndex(prompt, deviceName string) string {
	if deviceName == "" {
		deviceName = "Google Authenticator"
	}
	re := regexp.MustCompile(`(?i)(\d+)\s*:\s*` + regexp.QuoteMeta(deviceName))
	if m := re.FindStringSubmatch(prompt); m != nil {
		return m[1]
	}
	return "0"
}
