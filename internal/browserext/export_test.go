package browserext

// SetTrace lets external tests see the relay's messages.
func SetTrace(r *Relay, fn func(direction string, message any)) { r.trace = fn }
