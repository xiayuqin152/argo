//go:build !unix

package providers

import "os"

func suggestionFileOwnedByCurrentUser(info os.FileInfo) bool {
	return info != nil
}
