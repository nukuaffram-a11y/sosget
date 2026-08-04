# sosget

Desktop tool for Scality support engineers. It connects to the Scality SFTP server, lists the files in a customer folder sorted by date, and lets you select and download them - all from a native GUI window. You can jump straight to a folder by typing a customer email or SSO username, or browse and search the full list of customer folders when you are not sure of the exact name.

---

## Prerequisites

### Go

Install Go 1.22 or later from https://go.dev/dl/

Verify:
```sh
go version
```

### Platform dependencies (required by the GUI framework - Fyne)

Fyne renders natively using OpenGL and requires a C compiler and system graphics libraries.

#### macOS

Install Xcode Command Line Tools:
```sh
xcode-select --install
```

That's it - no extra libraries needed.

#### Linux

Install GCC and the OpenGL/X11 development libraries. Pick the command for your distro:

```sh
# Debian / Ubuntu
sudo apt install gcc libgl1-mesa-dev xorg-dev

# Fedora / RHEL
sudo dnf install gcc mesa-libGL-devel libXcursor-devel libXrandr-devel \
     libXinerama-devel libXi-devel

# Arch
sudo pacman -S gcc mesa libxcursor libxrandr libxinerama libxi
```

#### Windows

1. Install [Go for Windows](https://go.dev/dl/)
2. Install [TDM-GCC](https://jmeubank.github.io/tdm-gcc/) (provides the C compiler `gcc.exe`)
3. Make sure both `go` and `gcc` are on your `PATH`

Verify:
```sh
go version
gcc --version
```

---

## Build

Clone the repo and build for your current platform:

```sh
git clone https://github.com/lucasmlousada-scality/sosget.git
cd sosget
make build
```

This produces a `sosget` binary (or `sosget.exe` on Windows) in the current directory.

### Manual build (if `make` is not available on Windows)

```sh
go build -o sosget ./cmd/sosget
```

---

## First run - configuration

Run the binary once to open the GUI:

```sh
./sosget          # macOS / Linux
sosget.exe        # Windows
```

On first launch the **Settings** dialog opens automatically. Fill in:

| Field | Value |
|---|---|
| SFTP Username | Your Scality SSO username (e.g. `jane.doe`) |
| SFTP Password | Your Scality SSO password - stored in the OS keychain, never on disk |
| Download folder | Where downloaded files will be saved (defaults to `~/Downloads`) |

Click **Save**. Settings are written to:

- **macOS / Linux**: `~/.config/sosget/config.json` (username + folder only - password goes to the OS keychain)
- **Windows**: `%AppData%\sosget\config.json`

To change settings later, click **⚙ Settings** in the main window.

---

## Usage

1. Open a terminal and start the app:
   ```sh
   ./sosget
   ```

2. Open your authenticator app (e.g. Google Authenticator or OneLogin Protect) and enter the current 6-digit code in the **OTP code** field. The OTP is always required - it authenticates the session for both ways of finding a folder below.

3. Optionally, in the **Email / username (optional)** field, enter either:

   - **An email**, e.g. `username@customer.com` - the app detects the `@`, fuzzy-matches it against the customer folders on the server, and finds the right one (offering a choice if several match).
   - **A username**, e.g. `jane.doe` - with no `@`, the app uses it directly as the folder name, no matching.

   Leave this field blank if you don't know the exact folder - you'll get the folder browser instead (see step 4).

4. Choose how to reach the folder:

   - **Click Connect** to authenticate and resolve the folder:
     - Folder typed and found -> its files are listed straight away.
     - Field left blank, or the email/username has no match (or the folder doesn't exist) -> the **folder browser opens automatically** so you can search the full customer list. The session stays open, so no need to re-enter an OTP.
   - **Click 📁 Browse folders** to go straight to the searchable list of every customer folder. This button is greyed out until an OTP code is entered (a code is needed to open the session); once you are connected it stays available as a shortcut.

   In the folder browser, type any part of the name (case-insensitive, order doesn't matter - e.g. `jane sodexo` finds `jane.doe.sodexo`), pick a folder, and click **Select** to list its files.

   Under the hood the app connects to `ftp.scality.com`, navigates to `/customers/chroot-{username}/home/{username}/`, and lists files newest first. The status line is colored: blue while working, green on success, red on error.

5. Tick the files you want to download. Optionally tick **Extract after download** to automatically unpack `.tar.xz` / `.tar.gz` / `.tar` archives (file names that exceed the 255-byte filesystem limit are written with a truncated name rather than failing the whole extraction).

6. Click **Download Selected (N)**.
   - Files are saved to your configured download folder.
   - The status bar shows per-file download percentage and confirms when done.
   - After each download the file size is verified against the server to catch truncated transfers.

---

## Headless / scripted setup

If you need to configure the tool on a server without a display, use the CLI mode:

```sh
./sosget configure
```

This prompts for username and password in the terminal and writes the same config file that the GUI uses.

## Other commands

```sh
./sosget --version    # print the build version and exit
./sosget --help       # show usage
```

---

## Notes

- The SFTP host (`ftp.scality.com`), port (`22`), and base path (`/customers`) are hardcoded - they never change for Scality support use.
- The server's SSH host key is verified against `~/.ssh/known_hosts`. The first connection records the key (trust-on-first-use); if the key later changes the connection is refused, which guards against man-in-the-middle attacks. If the server key legitimately changes, remove the old `ftp.scality.com` line from `~/.ssh/known_hosts`.
- Credentials are stored in the OS keychain (macOS Keychain, Windows Credential Manager, Linux Secret Service). The config file on disk contains only non-sensitive settings.
- OTP codes are single-use; the field is cleared after each Connect attempt.
- Downloaded sosreports are excluded from git by `.gitignore` - they will never be accidentally committed if you run `sosget` from inside the repo directory.
