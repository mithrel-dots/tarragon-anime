package anime

import "context"

type actionProgressKey struct{}

// WithActionProgress attaches a reporter for the stages of a playback action.
// The action calls report synchronously, before it returns.
func WithActionProgress(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, actionProgressKey{}, report)
}

func reportActionProgress(ctx context.Context, message string) {
	if report, _ := ctx.Value(actionProgressKey{}).(func(string)); report != nil && ctx.Err() == nil {
		report(message)
	}
}

// WatchChanges subscribes to changes to saved watch history and AniList sign-in.
// Each subscriber can have one pending notification; re-read current state on receipt.
func (s *Service) WatchChanges() (<-chan struct{}, func()) {
	changes := make(chan struct{}, 1)
	s.changeMu.Lock()
	if s.rootCtx.Err() != nil {
		close(changes)
	} else {
		if s.changeWatchers == nil {
			s.changeWatchers = make(map[chan struct{}]struct{})
		}
		s.changeWatchers[changes] = struct{}{}
	}
	s.changeMu.Unlock()
	return changes, func() {
		s.changeMu.Lock()
		defer s.changeMu.Unlock()
		if _, ok := s.changeWatchers[changes]; ok {
			delete(s.changeWatchers, changes)
			close(changes)
		}
	}
}

func (s *Service) notifyChange() {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	for changes := range s.changeWatchers {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
}
