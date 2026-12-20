package board

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"gogetjob/internal/source"
)

// CustomSystem is the system of a company whose jobs are on its own site, or
// whose website points to no job system.
const CustomSystem = "custom"

// countrySecondLevels are the words before a country that belong to the ending
// of a host name: in "example.co.uk" the ending is "co.uk".
var countrySecondLevels = []string{"ac", "co", "com", "gov", "net", "org"}

// SystemName returns the job system of a website without a board, one name for
// all its companies: the registered name of the host JobSystem, or CustomSystem.
//
//	jobs.example-ats.test       → example-ats.test
//	example-co.example.co.uk    → example.co.uk
//
// A host with a hidden character is no name that can be typed: CustomSystem.
func (found Resolution) SystemName() string {
	if !isUsableSlug(found.JobSystem) {
		return CustomSystem
	}
	return registeredName(strings.TrimSuffix(strings.ToLower(found.JobSystem), "."))
}

// registeredName cuts the subdomains off host. It knows the common endings of
// two words, not all of them: a rare one only gives the count a longer list.
func registeredName(host string) string {
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	labels := strings.Split(host, ".")
	kept := 2
	if len(labels) > 2 && len(labels[len(labels)-1]) == 2 && slices.Contains(countrySecondLevels, labels[len(labels)-2]) {
		kept = 3
	}
	return strings.Join(labels[max(0, len(labels)-kept):], ".")
}

// companyPage returns address, a page of a job system, as it is stored. "" means
// that it names no company (the home page of the system) or cannot be stored.
func companyPage(address *url.URL) string {
	isSystemHome := strings.Trim(address.Path, "/") == "" && address.RawQuery == "" && siteOf(address) == registeredName(siteOf(address))
	if isSystemHome {
		return ""
	}
	return storableAddress(address)
}

// storableAddress returns address, which a website wrote, without its "#part".
// "" means that it must not be stored or printed: it has a password or a hidden
// character, or it is endless.
func storableAddress(address *url.URL) string {
	text, _, _ := strings.Cut(address.String(), "#")
	if address.User != nil || !isUsableSlug(text) {
		return ""
	}
	return text
}

// ReadUnsupported returns the board of a company that was saved without one:
// its address is a board address by now (ReadAddress), or there is a client
// called like its system, which takes the address as a slug. It sends no request.
func ReadUnsupported(sources map[string]source.Source, system, address string) (ats, slug string, isBoard bool) {
	if parsed, err := url.Parse(address); err == nil {
		if ats, slug, isBoard := ReadAddress(sources, parsed); isBoard {
			return ats, slug, true
		}
	}
	if sources[system] != nil && isSlugOf(sources, system, address) {
		return system, address, true
	}
	return "", "", false
}

// IsSamePage reports whether two addresses name one page, also when they are
// written with or without "www." or a slash at the end.
func IsSamePage(address, other string) bool {
	parsed, err := url.Parse(address)
	parsedOther, otherErr := url.Parse(other)
	return err == nil && otherErr == nil && pageKey(parsed) == pageKey(parsedOther)
}

// IsSameHost reports whether two addresses are on one host, "www." or not.
func IsSameHost(address, other string) bool {
	parsed, err := url.Parse(address)
	parsedOther, otherErr := url.Parse(other)
	return err == nil && otherErr == nil && siteOf(parsed) != "" && siteOf(parsed) == siteOf(parsedOther)
}
