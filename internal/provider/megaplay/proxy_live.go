//go:build live

package megaplay

// PlaybackOrigin identifies this proxy's listener for local smoke probes.
func (p *Proxy) PlaybackOrigin() string { return p.baseURL }
