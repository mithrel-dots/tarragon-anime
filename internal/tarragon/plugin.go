package tarragon

import (
	"context"
	"fmt"
	"log"
	"strings"

	"tarragon-anime/internal/anime"
)

const openAniList = "Open on AniList"

type animeService interface {
	Search(context.Context, string) ([]anime.Media, error)
	Episodes(context.Context, int) ([]anime.Episode, error)
	Play(context.Context, int, int, string) error
	PlayEpisode(context.Context, anime.Episode) error
	ContinueWatching(context.Context, int) ([]anime.Resume, error)
	ResumeMedia(context.Context, int, string) error
	Providers() []string
	List(context.Context, string) ([]anime.ListItem, error)
	SetListStatus(context.Context, int, string) error
	OpenMedia(context.Context, int) error
	SignedIn() bool
	Account(context.Context) string
	StartLogin(context.Context) error
	Logout(context.Context) error
}

// selection records what an atomic action should act on, because Tarragon only
// returns a result ID when an action is invoked.
type selection struct {
	episode  anime.Episode
	mediaID  int
	numbered bool
	provider string
}

type Plugin struct {
	service  animeService
	logger   *log.Logger
	pluginID string
}

func NewPlugin(service animeService, pluginID string, logger *log.Logger) *Plugin {
	if pluginID == "" {
		pluginID = "anime"
	}
	return &Plugin{service: service, logger: logger, pluginID: pluginID}
}

func (p *Plugin) Request(ctx context.Context, _, text string) Payload {
	query, err := anime.ParseQuery(text)
	if err != nil {
		return errorPayload(err)
	}
	switch query.Command {
	case anime.CommandSearch:
		if strings.TrimSpace(query.Text) == "" {
			return p.continueWatching(ctx)
		}
		media, err := p.service.Search(ctx, query.Text)
		if err != nil {
			return errorPayload(err)
		}
		results := make([]Result, 0, len(media))
		for index, item := range media {
			description := item.Format
			if item.Episodes > 0 {
				description = fmt.Sprintf("%s | %d episodes", item.Format, item.Episodes)
			}
			results = append(results, Result{
				ID: fmt.Sprintf("media:%d", item.ID), Label: item.Title,
				Description: description, Score: resultScore(index), Icon: "video-x-generic",
				Category: "anime", PreviewPath: item.CoverURL,
				Ref: aniListRef(item.ID), Actions: p.mediaActions(item.ID),
				target: selection{mediaID: item.ID},
			})
		}
		return Payload{Results: results}
	case anime.CommandEpisodes:
		episodes, err := p.service.Episodes(ctx, query.MediaID)
		if err != nil {
			return errorPayload(err)
		}
		results := make([]Result, 0, len(episodes))
		for index, episode := range episodes {
			results = append(results, Result{
				ID: episode.ResultID(), Label: fmt.Sprintf("Episode %d", episode.Number),
				Description: episode.Title, Score: resultScore(index), Icon: "media-playback-start",
				Category: "anime", Actions: []Action{{Name: "play"}, {Name: openAniList}, p.chooseProvider(episode.MediaID, episode.Number)},
				target: selection{episode: episode},
			})
		}
		return Payload{Ordered: true, Results: results}
	case anime.CommandList:
		if !p.service.SignedIn() {
			return errorPayload(fmt.Errorf("sign in to AniList before viewing lists"))
		}
		items, err := p.service.List(ctx, query.ListStatus)
		if err != nil {
			return errorPayload(err)
		}
		results := make([]Result, 0, len(items))
		for index, item := range items {
			description := listDescription(item.Status, item.Progress, item.Media.Episodes)
			results = append(results, Result{
				ID: fmt.Sprintf("media:%d", item.Media.ID), Label: item.Media.Title, Description: description,
				Score: resultScore(index), Icon: "video-x-generic", Category: "anime",
				PreviewPath: item.Media.CoverURL, Ref: aniListRef(item.Media.ID), Actions: p.mediaActions(item.Media.ID),
				target: selection{mediaID: item.Media.ID},
			})
		}
		return Payload{Results: results}
	case anime.CommandLogin:
		return Payload{Results: []Result{p.accountResult(ctx, 1)}}
	case anime.CommandLogout:
		if !p.service.SignedIn() {
			return Payload{Results: []Result{{
				ID: "auth:logout", Label: "Not signed in to AniList",
				Score: 1, Icon: "system-users", Category: "anime",
			}}}
		}
		return Payload{Results: []Result{{
			ID: "auth:logout", Label: "Sign out of AniList",
			Description: "Remove the stored access token", Score: 1,
			Icon: "system-users", Category: "anime", Actions: []Action{{Name: "logout"}},
		}}}
	case anime.CommandPlay:
		episode := anime.Episode{MediaID: query.MediaID, Number: query.Episode}
		return Payload{Results: []Result{{
			ID: episode.ResultID(), Label: fmt.Sprintf("Play episode %d", episode.Number),
			Description: fmt.Sprintf("AniList %d", episode.MediaID), Score: 1, Icon: "media-playback-start",
			Category: "anime", Actions: []Action{{Name: "play"}, {Name: openAniList}, p.chooseProvider(episode.MediaID, episode.Number)},
			target: selection{episode: episode, numbered: true},
		}}}
	case anime.CommandProviders:
		names := p.service.Providers()
		results := make([]Result, 0, len(names))
		for index, name := range names {
			result := Result{
				ID: fmt.Sprintf("provider:%s:%d:%d", name, query.MediaID, query.Episode), Label: name,
				Description: fmt.Sprintf("Play episode %d with %s", query.Episode, name),
				Score:       resultScore(index), Icon: "media-playback-start", Category: "anime",
				Actions: []Action{{Name: "play"}},
				target:  selection{episode: anime.Episode{MediaID: query.MediaID, Number: query.Episode}, numbered: true, provider: name},
			}
			if query.Episode == 0 {
				result.Description, result.Actions = "Resume with "+name, []Action{{Name: "resume"}}
				result.target = selection{mediaID: query.MediaID, provider: name}
			}
			results = append(results, result)
		}
		return Payload{Ordered: true, Results: results}
	default:
		return errorPayload(fmt.Errorf("unsupported query"))
	}
}

func (p *Plugin) Select(ctx context.Context, message Message) (bool, string) {
	if !message.admitted {
		return false, "Selection is stale; search again"
	}
	if message.Plugin != "" && message.Plugin != p.pluginID {
		return false, "Selection was routed to the wrong plugin"
	}
	if message.ResultID == "auth:status" {
		return true, "Already signed in to AniList"
	}
	switch message.Action {
	case "login":
		if err := p.service.StartLogin(ctx); err != nil {
			p.logger.Printf("AniList sign-in failed: %v", err)
			return false, err.Error()
		}
		return true, "Opened AniList sign-in"
	case "logout":
		if err := p.service.Logout(ctx); err != nil {
			p.logger.Printf("AniList sign-out failed: %v", err)
			return false, err.Error()
		}
		return true, "Signed out of AniList"
	case "play", "resume", "watching", "planning", "completed", openAniList:
	default:
		return false, fmt.Sprintf("Unsupported action %q", message.Action)
	}
	target := message.target
	if message.Action == openAniList {
		mediaID := target.mediaID
		if mediaID == 0 {
			mediaID = target.episode.MediaID
		}
		if err := p.service.OpenMedia(ctx, mediaID); err != nil {
			return false, err.Error()
		}
		return true, "Opened AniList page"
	}
	if (message.Action == "play") != (target.episode.Number > 0) {
		return false, "Action is unavailable for this result"
	}
	if message.Action == "watching" || message.Action == "planning" || message.Action == "completed" {
		status := animeStatus(message.Action)
		if err := p.service.SetListStatus(ctx, target.mediaID, status); err != nil {
			return false, err.Error()
		}
		return true, fmt.Sprintf("Moved to AniList %s list", message.Action)
	}
	if target.mediaID != 0 {
		if err := p.service.ResumeMedia(ctx, target.mediaID, target.provider); err != nil {
			p.logger.Printf("resume failed result_id=%s error=%v", message.ResultID, err)
			return false, err.Error()
		}
		return true, "Resumed playback"
	}
	var err error
	if target.numbered {
		err = p.service.Play(ctx, target.episode.MediaID, target.episode.Number, target.provider)
	} else {
		err = p.service.PlayEpisode(ctx, target.episode)
	}
	if err != nil {
		p.logger.Printf("playback failed result_id=%s error=%v", message.ResultID, err)
		return false, err.Error()
	}
	return true, "Started playback"
}

func (p *Plugin) continueWatching(ctx context.Context) Payload {
	entries, err := p.service.ContinueWatching(ctx, 20)
	if err != nil {
		return errorPayload(err)
	}
	results := make([]Result, 0, len(entries))
	for index, entry := range entries {
		action := "Resume"
		if !entry.Continues {
			action = "Next"
		}
		description := fmt.Sprintf("%s episode %d", action, entry.Episode)
		if entry.TotalEpisodes > 0 {
			description = fmt.Sprintf("%s episode %d of %d", action, entry.Episode, entry.TotalEpisodes)
		}
		results = append(results, Result{
			ID: fmt.Sprintf("media:%d", entry.MediaID), Label: entry.Title, Description: description,
			Score: resultScore(index), Icon: "media-playback-start", Category: "anime",
			PreviewPath: entry.PreviewPath, Ref: aniListRef(entry.MediaID), Actions: p.mediaActions(entry.MediaID),
			target: selection{mediaID: entry.MediaID},
		})
	}
	// Surfacing account state here keeps progress synchronization discoverable
	// without requiring the user to know the login command.
	results = append(results, p.accountResult(ctx, resultScore(len(results))))
	return Payload{Results: results}
}

func (p *Plugin) mediaActions(mediaID int) []Action {
	actions := []Action{
		{Name: "resume"},
		{Name: openAniList},
		{
			Name: "Episodes", Type: "open", Title: "Episodes",
			Destination: &Destination{Plugin: p.pluginID, Text: fmt.Sprintf("episodes %d", mediaID)},
		},
		p.chooseProvider(mediaID, 0),
	}
	if p.service.SignedIn() {
		actions = append(actions,
			Action{Name: "watching", Type: "keep_open"},
			Action{Name: "planning", Type: "keep_open"},
			Action{Name: "completed", Type: "keep_open"},
		)
	}
	return actions
}

// chooseProvider opens the provider list; without an episode it resumes.
func (p *Plugin) chooseProvider(mediaID, episode int) Action {
	text := fmt.Sprintf("providers %d", mediaID)
	if episode > 0 {
		text = fmt.Sprintf("providers %d %d", mediaID, episode)
	}
	return Action{
		Name: "Choose provider", Type: "open", Title: "Choose provider",
		Destination: &Destination{Plugin: p.pluginID, Text: text},
	}
}

func aniListRef(mediaID int) *ResultRef {
	return &ResultRef{Type: "url", Value: fmt.Sprintf("https://anilist.co/anime/%d", mediaID)}
}

func listDescription(status string, progress, total int) string {
	label := strings.ToLower(status)
	if label == "current" {
		label = "watching"
	}
	if progress <= 0 {
		return label
	}
	if total > 0 {
		return fmt.Sprintf("%s | episode %d of %d", label, progress, total)
	}
	return fmt.Sprintf("%s | episode %d", label, progress)
}

func animeStatus(action string) string {
	if action == "watching" {
		return "CURRENT"
	}
	return strings.ToUpper(action)
}

// accountResult reports AniList sign-in state. When already signed in the
// result is informational and exposes no actions.
func (p *Plugin) accountResult(ctx context.Context, score float64) Result {
	if !p.service.SignedIn() {
		return Result{
			ID: "auth:login", Label: "Sign in to AniList",
			Description: "Authorize progress synchronization in your browser",
			Score:       score, Icon: "system-users", Category: "anime",
			Actions: []Action{{Name: "login"}},
		}
	}
	description := "Progress synchronization is active"
	if name := p.service.Account(ctx); name != "" {
		description = fmt.Sprintf("Signed in as %s", name)
	}
	return Result{
		ID: "auth:status", Label: "AniList connected", Description: description,
		Score: score, Icon: "system-users", Category: "anime",
	}
}

func resultScore(index int) float64 {
	score := 1 - float64(index)*0.01
	if score < 0.01 {
		return 0.01
	}
	return score
}

func errorPayload(err error) Payload {
	return Payload{Results: []Result{{
		ID: "error", Label: "Anime plugin error", Description: err.Error(),
		Score: 1, Icon: "dialog-error", Category: "anime",
	}}}
}
