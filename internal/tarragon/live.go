package tarragon

// WatchChanges forwards optional service invalidation notifications.
func (p *Plugin) WatchChanges() (<-chan struct{}, func()) {
	if service, ok := p.service.(interface {
		WatchChanges() (<-chan struct{}, func())
	}); ok {
		return service.WatchChanges()
	}
	return nil, func() {}
}
