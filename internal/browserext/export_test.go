package browserext

// SetTrace lets external tests see the relay's messages.
func SetTrace(r *Relay, fn func(direction string, message any)) { r.trace = fn }

// SetBuild makes the relay stand for a Koder with another extension build.
func SetBuild(r *Relay, build string) { r.build = build }

// WriteDirWithBuild writes Koder's own copy of the extension as another
// build, as an upgraded Koder would.
func WriteDirWithBuild(dir, koderURL, token, build string) error {
	files, err := filesWithBuild(koderURL, token, true, build)
	if err != nil {
		return err
	}
	return writeFiles(dir, files)
}
