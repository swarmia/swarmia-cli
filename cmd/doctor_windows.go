package cmd

// othersCanWrite isn't checked on Windows, whose permissions are ACLs.
func othersCanWrite(string) string { return "" }

// slowFilesystem isn't checked on Windows.
func slowFilesystem(string) string { return "" }
