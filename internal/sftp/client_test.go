package sftp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeviceIndex(t *testing.T) {
	prompt := "Second factor devices found:\n0: Google Authenticator\n1: OneLogin Protect\nEnter a number:"

	// Matches the requested device by its menu index.
	assert.Equal(t, "0", deviceIndex(prompt, "Google Authenticator"))
	assert.Equal(t, "1", deviceIndex(prompt, "OneLogin Protect"))

	// Unknown device falls back to "0".
	assert.Equal(t, "0", deviceIndex(prompt, "Nonexistent Device"))

	// Empty device name defaults to Google Authenticator (index 0 here).
	assert.Equal(t, "0", deviceIndex(prompt, ""))
}

func TestIsDeviceChooser(t *testing.T) {
	assert.True(t, isDeviceChooser("second factor devices found"))
	assert.True(t, isDeviceChooser("please choose a device"))
	assert.True(t, isDeviceChooser("enter a number"))
	assert.False(t, isDeviceChooser("password:"))
	assert.False(t, isDeviceChooser("verification code:"))
}

func TestContainsAny(t *testing.T) {
	assert.True(t, containsAny("the password field", "password", "passwd"))
	assert.True(t, containsAny("enter passwd now", "password", "passwd"))
	assert.False(t, containsAny("token code", "password", "passwd"))
}

func TestCustomerPathForUser(t *testing.T) {
	got := CustomerPathForUser("/customers", "jane.doe")
	assert.Equal(t, "/customers/chroot-jane.doe/home/jane.doe", got)
}

func TestFolderScore(t *testing.T) {
	// scoreFor returns the score that FindCustomerFolders would assign to a
	// given folder name for a given email, without hitting the SFTP server.
	scoreFor := func(email, folderName string) int {
		localPart := email
		var domainWithoutTLD string
		if i := strings.Index(email, "@"); i >= 0 {
			localPart = email[:i]
			domain := email[i+1:]
			if j := strings.LastIndex(domain, "."); j >= 0 {
				domainWithoutTLD = strings.ToLower(domain[:j])
			} else {
				domainWithoutTLD = strings.ToLower(domain)
			}
		}
		needle := strings.ToLower(localPart)
		combined := needle
		if domainWithoutTLD != "" {
			combined = needle + "." + domainWithoutTLD
		}
		emailTokens := splitTokens(needle)
		username := strings.ToLower(strings.TrimPrefix(folderName, "chroot-"))
		switch {
		case username == combined:
			return 5
		case username == needle:
			return 4
		case strings.HasPrefix(needle, username+"."):
			return 3
		case tokenSubsequence(splitTokens(username), emailTokens):
			return 2
		case strings.HasPrefix(username, needle+"."):
			return 2
		case strings.Contains(needle, username) || strings.Contains(username, needle):
			return 1
		}
		return 0
	}

	// localpart.domain_without_tld wins (score 5)
	assert.Equal(t, 5, scoreFor("it@cloudedge.ch", "chroot-it.cloudedge"))

	// exact local part match (score 4)
	assert.Equal(t, 4, scoreFor("jorge.casado.v@gmv.com", "chroot-jorge.casado.v"))

	// local part has extra suffix (score 3)
	assert.Equal(t, 3, scoreFor("atul.belwal.ext@sodexo.com", "chroot-atul.belwal"))

	// folder tokens are subsequence of email local-part tokens (score 2)
	assert.Equal(t, 2, scoreFor("dici-list-opssysteme@tf1.fr", "chroot-dici.opssysteme"))

	// score-5 beats score-4: it.cloudedge preferred over bare "it" for it@cloudedge.ch
	assert.Greater(t,
		scoreFor("it@cloudedge.ch", "chroot-it.cloudedge"),
		scoreFor("it@cloudedge.ch", "chroot-it"),
	)

	// dici.opssysteme must be found (non-zero score) for the list alias email
	assert.Greater(t, scoreFor("dici-list-opssysteme@tf1.fr", "chroot-dici.opssysteme"), 0)
}

func TestSplitTokens(t *testing.T) {
	assert.Equal(t, []string{"dici", "list", "opssysteme"}, splitTokens("dici-list-opssysteme"))
	assert.Equal(t, []string{"atul", "belwal", "ext"}, splitTokens("atul.belwal.ext"))
	assert.Equal(t, []string{"it"}, splitTokens("it"))
}

func TestTokenSubsequence(t *testing.T) {
	assert.True(t, tokenSubsequence([]string{"dici", "opssysteme"}, []string{"dici", "list", "opssysteme"}))
	assert.True(t, tokenSubsequence([]string{"atul", "belwal"}, []string{"atul", "belwal", "ext"}))
	assert.False(t, tokenSubsequence([]string{"dici", "xyz"}, []string{"dici", "list", "opssysteme"}))
	assert.True(t, tokenSubsequence([]string{}, []string{"a", "b"})) // empty sub always matches
}

func TestFilterFolders(t *testing.T) {
	folders := []string{
		"jane.doe.sodexo",
		"jorge.casado.v",
		"atul.belwal",
		"it.cloudedge",
		"dici.opssysteme",
	}

	// Empty query returns everything (as a copy).
	all := FilterFolders(folders, "")
	assert.Equal(t, folders, all)
	assert.NotSame(t, &folders, &all)

	// Single substring, case-insensitive.
	assert.Equal(t, []string{"jane.doe.sodexo"}, FilterFolders(folders, "SODEXO"))

	// Multiple tokens must all match, order-independent, separators ignored.
	assert.Equal(t, []string{"jane.doe.sodexo"}, FilterFolders(folders, "jane sodexo"))
	assert.Equal(t, []string{"jane.doe.sodexo"}, FilterFolders(folders, "sodexo-jane"))
	assert.Equal(t, []string{"jane.doe.sodexo"}, FilterFolders(folders, "jane.doe"))

	// No match returns empty.
	assert.Empty(t, FilterFolders(folders, "nonexistent"))

	// Partial token matches substrings anywhere ("cas" only in jorge.casado.v).
	assert.Equal(t, []string{"jorge.casado.v"}, FilterFolders(folders, "cas"))
}
