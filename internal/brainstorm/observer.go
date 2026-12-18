package brainstorm

import (
	"errors"
	"strings"

	"fiatjaf.com/nostr"
)

var ErrInvalidObserver = errors.New("supply a single valid observer public key")

// Resolve an inline NIP-50 observer before hashing the query. Otherwise a
// personal query can be cached and reconciled under the root observer.
func (req *SearchRequest) resolveObserver(root, caller string) error {
	observer := strings.ToLower(strings.TrimSpace(req.ObserverPubkey))
	var terms []string
	waived := false
	for _, term := range strings.Fields(req.Query) {
		lower := strings.ToLower(term)
		if key, ok := strings.CutPrefix(lower, "observer:"); ok {
			if key == "me" {
				if !nostr.IsValid32ByteHex(caller) {
					return ErrObserverAuth
				}
				key = caller
			}
			if !nostr.IsValid32ByteHex(key) || (observer != "" && observer != key) {
				return ErrInvalidObserver
			}
			observer = key
			continue
		}
		if strings.Contains(lower, "observer:") {
			return ErrInvalidObserver
		}
		waived = waived || strings.Contains(lower, "include:spam")
		terms = append(terms, term)
	}
	if observer == "" {
		observer = root
	}
	if observer != "" && !nostr.IsValid32ByteHex(observer) {
		return ErrInvalidObserver
	}
	if waived {
		if observer != root {
			return ErrInvalidObserver
		}
		observer = ""
	}
	req.Query = strings.Join(terms, " ")
	req.ObserverPubkey = observer
	return nil
}
