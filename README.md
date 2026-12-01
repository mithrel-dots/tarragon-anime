# Tarragon Anime

Anime playback for Tarragon with AniList metadata and mpv.

## Launcher interactions

- Choose **Episodes** on a title to browse episodes in order. In a launcher
  with navigation support, Back returns to the previous view.
- Choose **Choose provider** on a title or episode to play it from one specific
  provider, even one missing from your config. That playback keeps the
  provider for the next episodes; your config is not changed.
- Move a title to **watching**, **planning**, or **completed** without closing
  the list. Tarragon refreshes the list after a successful move.
- Leave `@anime` open to see Continue Watching update when playback progress
  is saved. Closing the view stops its updates, not playback.
- Launchers that display action progress can show what Play or Resume is
  waiting for. If another playback is already starting, a second click is
  rejected rather than queued; you can still browse or edit lists.
- Media rows expose the public AniList page URL to compatible cross-plugin
  actions, never the resolved stream URL.

These interactions use Tarragon's [scoped and live plugin protocol](https://github.com/mithrel-dots/TarraGon/blob/96f9db3/docs/plugins.md)
over the existing Unix socket. After upgrading the plugin and its manifest,
restart the plugin so Tarragon registers the new capabilities.

## AniList sync after upgrading

Your local watch history is retained. Older queued updates with no verifiable
owner stay on disk and are never uploaded. Pending updates stay tied to the
credential that queued them until its AniList account is verified. A replacement
sign-in can retry verified updates only for the same AniList account.

## Playback without Chromium

Set the following in `~/.config/tarragon/anime.toml` (or
`$XDG_CONFIG_HOME/tarragon/anime.toml`):

```toml
providers = ["anipub"]
preferred_quality = "best" # also "worst" or a resolution such as "720p"
translation = "sub"        # or "dub"

[browser]
enabled = false
```

AniPub resolves MegaPlay sources over HTTP using the AES parameters published
in the player's current JavaScript. It selects the requested quality, the
audio track for the requested translation when a release has several, and,
for subbed playback, the full English subtitle track. A bounded loopback proxy
serves playlists and relays media with the correct filenames and MIME types:
the upstream serves video segments with `.jpg`, `.html`, and similar extensions
that current FFmpeg rejects. mpv needs no special FFmpeg options.

The plugin must remain running while a proxied stream plays. Provider lookup
cancellation does not stop that stream. Closing the plugin stops its proxy.
Episode lists are cached for one minute to avoid repeated catalogue rate limits;
resolved streams are cached for five minutes and invalidated after playback errors.

Native provider HTTP(S) and MegaPlay relay requests ignore environment proxy
settings (`HTTP_PROXY` and `HTTPS_PROXY`) and refuse non-public destinations,
including redirects. The plugin's local playback endpoints still intentionally
listen on loopback for mpv. Chromium and mpv manage their own outbound requests.

The default provider is still `allanime`; use the configuration above to select
browser-free playback. `animeflix` and `anineko` also use HTTP-only resolution
and can be included in `providers` when their upstreams are available.
Configured providers race concurrently: adding `allanime` with browser support
enabled can start Chromium even when another provider wins quickly.

With `[browser] enabled = true`, AniPub uses the managed browser as a fallback
if its native adapter fails. `[browser] auto_clearance = false` prevents visible
bot-check windows while still permitting headless resolution. Setting
`enabled = false` also disables AnimePahe's separate challenge-solving browser.

## Provider verification

Live checks on **2026-09-29**, from the test machine's network:

| Provider | Result |
| --- | --- |
| AniPub | Native sub/dub playback verified for episode 1 of Slime season 4, Frieren, and Cowboy Bebop. Uncached source resolution approximately 0.4–0.7 seconds, excluding catalogue lookup and player startup. Browser fallback playback also verified. |
| AllAnime | Frieren and Steins;Gate media verified; Slime season 4 and Kaiju No. 8 season 2 decoded through mpv. Fresh-profile clearance worked; Cowboy Bebop episode 1 returned no media after source retries. |
| AnimeFlix | Metadata worked; tested MyStream hosts returned HTTP 522/523. |
| AnimePahe | Requests remained blocked by an upstream Cloudflare challenge. |
| AniNeko | **2026-11-20:** `anineko.to` is offline (Cloudflare 522). The provider now uses `anineko.cc`, a separately registered AniNeko site with its own smaller catalogue (about 180 titles). One Piece and Slime season 4 sub/dub episode 1 (MegaPlay), plus Slime season 4 episode 24 (Embedz hard-subbed MP4), passed full-episode probes and decoded a frame through mpv. |

These are point-in-time checks. Live tests intentionally fail when an upstream
is down, challenged, rate-limited, or returns unplayable media.

**2026-10-02 update:** Re:ZERO season 4 episode 19 was verified through AniPub
without Chromium: 2,470 seconds of audio/video, a full English subtitle track,
and a decoded frame through the production mpv handoff. The native adapter now
also handles MegaPlay's current named AES defaults and `getSourcesNew` endpoint.

AniPub's catalogues can lag behind the player: Re:ZERO season 4 lists only
episodes 1–9, and Slime season 4 repeats links to 7–12 in place of 13–18. Explicit
episode numbers still take precedence over list position. For a requested
episode missing from a consistent `/play` catalogue, the plugin tries that
show's explicit episode route and validates the actual player and media before
selecting it. It never renumbers repeated links or guesses opaque `/video` IDs.

**2026-10-05 update:** Black Clover season 2 episode 1 (AniList `195604`) was
verified through AniPub without Chromium: 1,430 seconds of audio/video, English
subtitles, and a decoded frame through mpv. When title matching fails, AniPub
can now use AniList's MyAnimeList ID for the requested episode, even when the
airing count is stale or unknown. The player
must retain that exact ID, episode and translation, and its media is validated
before playback. This fallback does not save a MAL ID as a catalogue mapping.

**2026-10-22 update:** AniPub moved to `anipub.org`; the old `.xyz` catalogue
and player routes return 404. The provider now uses the new domain. Native
sub/dub playback was verified for Slime season 4, Frieren, and Cowboy Bebop,
plus the Black Clover season 2 premiere (sub), with full-episode audio/video
probes and decoded mpv frames. Frieren sub needed a retry after one timeout.
AnimeFlix's MyStream player moved to `ravok.buzz`; this host is now supported,
and Naruto Shippuden episode 1 and Slime season 4 episode 5 decoded with
Japanese audio/English subtitles and with English audio.
AniNeko still returns a database connection error;
AnimePahe still fails its Cloudflare challenge from this network.
AllAnime's Frieren (after retry) and Steins;Gate streams passed full-episode
audio/video probes; Cowboy Bebop still returned no matching media after all
source fallbacks. These failures remain visible in the opt-in live tests.

**2026-11-20 update:** MegaPlay now serves some releases, including Cowboy
Bebop, as one master for both sub and dub: video renditions with separate
Japanese, English, and German audio renditions, plus several labelled English
subtitle tracks such as `English (English 5.1 [Group])`. Like MegaPlay's own
player, AniPub selects Japanese audio for sub (Chinese when there is no
Japanese track) and English audio for dub, and refuses any other language. The
loopback proxy serves a local master with only the selected video and audio
renditions, so mpv plays them together. Subbed playback uses a bare `English`
track if present, otherwise the default (or first) full English track; signs
and songs, forced, and dub-script ("Dubtitles") tracks are never selected.
Native sub/dub playback was verified again for Slime season 4, Frieren, and
Cowboy Bebop, plus the Black Clover season 2 premiere (sub), with full-episode
audio/video probes and decoded mpv frames.

AllAnime's Frieren, Steins;Gate, and Cowboy Bebop episode 1 streams passed
full-episode audio/video probes in four consecutive runs. All three now play
through the site's own `Yt` source, which also fixes Cowboy Bebop. The one
failure seen came after a Cloudflare re-check: mkissa's API answered the
episode query with `NEED_CAPTCHA`, and the page showed its own interactive
"Security Check" instead of a player. Captures now report that as a bot
challenge (clearance required) rather than "no media request observed". The
clearance earned in the visible window lapsed after about half an hour, after
which every capture is challenged until a human ticks the check again. The site
also remembers the last source clicked in the profile. If you pick a source
marked with a warning in the clearance window, the next capture spends the
12-second no-media grace on it before falling back.

## Checks

Smoke-test all five providers and print a Markdown results table:

```sh
just smoke-providers
just smoke-providers -output results.md
```

Run from the repository root with `just`, Go, `mpv`, `ffprobe`, and Chromium installed.
The command exercises live matching, episode listing, stream resolution, and
media verification using representative titles, including sub/dub checks for
the HTTP providers. AllAnime checks full-episode audio/video with `ffprobe`;
the other providers also decode a frame with headless mpv. AllAnime may open a
browser clearance window. No watch progress is written.

The report includes pass/fail/skip counts, elapsed time, and failure details;
signed URLs are omitted. A provider passes only when all required title and
mode checks pass and confirm media verification. Exit status is nonzero for
failed or incomplete runs, making this suitable for manual checks or CI.
Upstream outages are reported as failures.
Allow several minutes; `just smoke-providers -timeout 5m` adjusts the per-provider
timeout (default 15 minutes). The optional output file is overwritten.

```sh
make check
make test-race
```

Network and real-browser integration tests are opt-in:

```sh
make test-live
```

To verify AniPub without Chromium, including full-episode audio/video probing
and one decoded frame through the production mpv handoff:

```sh
ANIME_LIVE_MEDIA=1 go test -tags=live -count=1 -v \
  -run '^TestLiveNativeStreams$' ./internal/provider/anipub
```

That check requires `mpv` and `ffprobe`; it opens no player window or audio
device and writes no watch progress. Avoid repeatedly running the catalogue
checks back-to-back: AniPub enforces a low per-minute request limit.

To verify Re:ZERO season 4 episode 19, including the stale-catalogue lookup:

```sh
ANIME_LIVE_MEDIA=1 go test -tags=live -count=1 -v \
  -run '^TestLiveReZeroSeason4Finale$' ./internal/provider/anipub
```

`ANIME_LIVE_FRESH=1` gives AllAnime tests temporary browser profiles.
`ANIME_LIVE_MEDIA=1` also enables playback checks for the other providers.
`ANIME_LIVE_EPISODE=1` changes the provider-race check from Slime season 4
episode 18 to episode 1, which AniPub advertises for browser-free testing.
`ANIME_LIVE_MEDIA_ID=189046 ANIME_LIVE_EPISODE=19` checks the Re:ZERO finale
through the configured provider race instead.
`ANIME_LIVE_MEDIA_ID=195604 ANIME_LIVE_EPISODE=1` checks the Black Clover premiere;
the browser-free provider check is `TestLiveBlackCloverSeason2Premiere` in
`./internal/provider/anipub` (with `-tags=live` and `ANIME_LIVE_MEDIA=1`).
See `internal/provider/animeflix/README.md` for MyStream-specific constraints.
