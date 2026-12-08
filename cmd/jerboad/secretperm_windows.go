package main

import "os"

// readableByOthers is false on Windows: Go synthesizes a file's mode from its
// read-only attribute, so the bits say nothing about who can read it. Access
// there is the file's ACL, which a file under the user's profile inherits from
// it.
func readableByOthers(os.FileInfo) bool { return false }
