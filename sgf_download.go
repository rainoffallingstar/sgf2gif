package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultDownloadUserAgent = "sgf2gif/1.0"
	defaultOGSBaseURL        = "https://online-go.com"
	defaultFoxBaseURL        = "https://www.foxwq.com"
	defaultFoxH5BaseURL      = "https://h5.foxwq.com"
	defaultXingzhenBaseURL   = "https://api.19x19.com"
	xingzhenBasicAuth        = "golaxy_web:xingzhen0730"
	maxDownloadWorkers       = 4
)

type remoteInputKind int

const (
	remoteInputUnknown remoteInputKind = iota
	remoteInputOGSGame
	remoteInputOGSUser
	remoteInputFoxGame
	remoteInputFoxUser
	remoteInputXingzhenGame
	remoteInputXingzhenUser
	remoteInputDirectSGF
)

type remoteInputSpec struct {
	kind     remoteInputKind
	raw      string
	url      string
	gameID   string
	user     string
	provider string
}

type sgfDownloadResult struct {
	filename string
	data     []byte
	// meta carries optional metadata for a manifest (provider, ids, result).
	meta map[string]string
}

type sgfDownloadOutput struct {
	path string
	data []byte
	meta map[string]string
}

type downloadManifestEntry struct {
	File string            `json:"file"`
	Meta map[string]string `json:"meta,omitempty"`
}

// writeDownloadManifest records what was downloaded, in output order, so an
// importer can reuse the fetched metadata instead of re-querying the source.
func writeDownloadManifest(path string, outputs []sgfDownloadOutput) error {
	entries := make([]downloadManifestEntry, 0, len(outputs))
	for _, out := range outputs {
		entries = append(entries, downloadManifestEntry{File: filepath.Base(out.path), Meta: out.meta})
	}
	body, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return saveBytes(path, append(body, '\n'))
}

type sgfDownloadSettings struct {
	client          *http.Client
	cookie          string
	limit           int
	ogsBaseURL      string
	foxBaseURL      string
	foxH5BaseURL    string
	xingzhenBaseURL string
}

// Fox encodes rank as dan*2+1: 18 = 1 dan, 19 = 2 dan, 21 = 4 dan.
type foxPlayerInfo struct {
	Result   int    `json:"result"`
	UID      int    `json:"uid"`
	Username string `json:"username"`
}

type foxChessEntry struct {
	ChessID      string `json:"chessid"`
	BlackUID     int    `json:"blackuid"`
	BlackNick    string `json:"blacknick"`
	BlackDan     int    `json:"blackdan"`
	WhiteUID     int    `json:"whiteuid"`
	WhiteNick    string `json:"whitenick"`
	WhiteDan     int    `json:"whitedan"`
	Winner       int    `json:"winner"`
	StartTime    string `json:"starttime"`
	EndTime      string `json:"endtime"`
	MoveNum      int    `json:"movenum"`
	BoardSize    int    `json:"boardsize"`
	Handicap     int    `json:"handicap"`
	Professional int    `json:"professional"`
	Title        string `json:"title"`
}

type foxChessListResponse struct {
	Result    int             `json:"result"`
	Uin       string          `json:"uin"`
	ChessList []foxChessEntry `json:"chesslist"`
}

type foxChessResponse struct {
	Result  int    `json:"result"`
	ChessID string `json:"chessid"`
	Chess   string `json:"chess"`
}

// Xingzhen (星阵围棋, 19x19.com) encodes dates as nested year/month/day maps and
// every identifier as a string, including a user account code that never
// changes when the nickname does.
type xingzhenDate struct {
	Year   int `json:"year"`
	Month  int `json:"month"`
	Day    int `json:"day"`
	Hour   int `json:"hour"`
	Minute int `json:"minute"`
	Second int `json:"second"`
}

type xingzhenGameTime struct {
	Date xingzhenDate `json:"date"`
	Time xingzhenDate `json:"time"`
}

type xingzhenGameEntry struct {
	ID         int64            `json:"id"`
	GameName   string           `json:"gamename"`
	BlackName  string           `json:"pb"`
	WhiteName  string           `json:"pw"`
	BlackCode  string           `json:"blackUserCode"`
	WhiteCode  string           `json:"whiteUserCode"`
	BlackLevel int              `json:"blackLevel"`
	WhiteLevel int              `json:"whiteLevel"`
	MoveNum    int              `json:"moveNum"`
	BoardSize  int              `json:"boardSize"`
	Rule       string           `json:"rule"`
	Komi       float64          `json:"komi"`
	Handicap   int              `json:"handicap"`
	GameResult string           `json:"gameResult"`
	GameType   string           `json:"gameType"`
	EndTime    xingzhenGameTime `json:"endTime"`
	CreateTime xingzhenGameTime `json:"createTime"`
}

type xingzhenGameListResponse struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Total        int                 `json:"total"`
		GameMetaList []xingzhenGameEntry `json:"gameMetaList"`
	} `json:"data"`
}

type xingzhenSGFResponse struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		ID       int64  `json:"id"`
		UserCode string `json:"userCode"`
		SGF      string `json:"sgf"`
	} `json:"data"`
}

type ogsPlayerLookupResponse struct {
	Count   int `json:"count"`
	Results []struct {
		ID       int    `json:"id"`
		Username string `json:"username"`
	} `json:"results"`
}

type ogsPlayerGamesResponse struct {
	Next    string `json:"next"`
	Results []struct {
		ID int `json:"id"`
	} `json:"results"`
}

var (
	ogsGameURLPattern = regexp.MustCompile(`/game/([0-9]+)`)
	ogsAPIURLPattern  = regexp.MustCompile(`/api/v1/games/([0-9]+)(/sgf)?/?$`)
	foxGameURLPattern = regexp.MustCompile(`/qipu/newlist/id/([^/.]+)\.html`)
	foxTitlePattern   = regexp.MustCompile(`(?is)<title>(.*?)</title>`)
	xingzhenGameURLPattern = regexp.MustCompile(`/sgf/([0-9]+)/?$`)
)

func downloadSGFs(opts *options) ([]sgfDownloadOutput, error) {
	spec, recognized, err := parseRemoteInputSpec(opts.inputPath)
	if err != nil {
		return nil, err
	}
	if !recognized {
		return nil, fmt.Errorf("download-sgf requires a remote source such as ogs:GAME_ID, ogs-user:USERNAME, fox-user:NAME, xingzhen-user:CODE, an OGS URL, or a Fox qipu URL")
	}

	results, err := fetchRemoteSGFs(spec, sgfDownloadSettingsFromOptions(opts))
	if err != nil {
		return nil, err
	}
	return planDownloadOutputs(opts.outputPath, results)
}

func resolveInputPathForParsing(opts *options) (string, func(), error) {
	if _, err := os.Stat(opts.inputPath); err == nil {
		return opts.inputPath, func() {}, nil
	}

	spec, recognized, err := parseRemoteInputSpec(opts.inputPath)
	if err != nil {
		return "", nil, err
	}
	if !recognized {
		return opts.inputPath, func() {}, nil
	}
	if spec.kind == remoteInputOGSUser || spec.kind == remoteInputFoxUser || spec.kind == remoteInputXingzhenUser {
		return "", nil, fmt.Errorf("batch source %q requires --download-sgf", opts.inputPath)
	}

	results, err := fetchRemoteSGFs(spec, sgfDownloadSettingsFromOptions(opts))
	if err != nil {
		return "", nil, err
	}
	if len(results) != 1 {
		return "", nil, fmt.Errorf("expected one remote SGF, got %d", len(results))
	}

	pattern := sanitizeFilename(strings.TrimSuffix(results[0].filename, ".sgf")) + "-*.sgf"
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, err
	}
	if _, err := tmp.Write(results[0].data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}

	cleanup := func() {
		_ = os.Remove(tmp.Name())
	}
	return tmp.Name(), cleanup, nil
}

func sgfDownloadSettingsFromOptions(opts *options) sgfDownloadSettings {
	return sgfDownloadSettings{
		client:          http.DefaultClient,
		cookie:          opts.downloadCookie,
		limit:           opts.downloadLimit,
		ogsBaseURL:      defaultOGSBaseURL,
		foxBaseURL:      defaultFoxBaseURL,
		foxH5BaseURL:    defaultFoxH5BaseURL,
		xingzhenBaseURL: defaultXingzhenBaseURL,
	}
}

func loadDownloadCookie(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return strings.TrimSpace(os.Getenv("SGF2GIF_COOKIE")), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func parseRemoteInputSpec(input string) (remoteInputSpec, bool, error) {
	value := strings.TrimSpace(input)
	if value == "" {
		return remoteInputSpec{}, false, nil
	}

	lower := strings.ToLower(value)
	switch {
	case strings.HasPrefix(lower, "ogs-user:"):
		user := strings.TrimSpace(value[len("ogs-user:"):])
		if user == "" {
			return remoteInputSpec{}, false, fmt.Errorf("ogs-user source is missing a username or player id")
		}
		return remoteInputSpec{kind: remoteInputOGSUser, raw: value, user: user, provider: "ogs"}, true, nil
	case strings.HasPrefix(lower, "ogs:"):
		game := strings.TrimSpace(value[len("ogs:"):])
		if game == "" {
			return remoteInputSpec{}, false, fmt.Errorf("ogs source is missing a game id or URL")
		}
		if looksLikeURL(game) {
			return parseRemoteInputSpec(game)
		}
		return remoteInputSpec{kind: remoteInputOGSGame, raw: value, gameID: game, provider: "ogs"}, true, nil
	case strings.HasPrefix(lower, "fox:"):
		ref := strings.TrimSpace(value[len("fox:"):])
		if ref == "" {
			return remoteInputSpec{}, false, fmt.Errorf("fox source is missing a qipu url or page id")
		}
		if !looksLikeURL(ref) {
			ref = foxGamePageURL(defaultFoxBaseURL, ref)
		}
		return remoteInputSpec{kind: remoteInputFoxGame, raw: value, url: ref, provider: "fox"}, true, nil
	case strings.HasPrefix(lower, "fox-user:"):
		user := strings.TrimSpace(value[len("fox-user:"):])
		if user == "" {
			return remoteInputSpec{}, false, fmt.Errorf("fox-user source is missing a username or uid")
		}
		return remoteInputSpec{kind: remoteInputFoxUser, raw: value, user: user, provider: "fox"}, true, nil
	case strings.HasPrefix(lower, "xingzhen-user:"):
		code := strings.TrimSpace(value[len("xingzhen-user:"):])
		if code == "" {
			return remoteInputSpec{}, false, fmt.Errorf("xingzhen-user source is missing a user code")
		}
		return remoteInputSpec{kind: remoteInputXingzhenUser, raw: value, user: code, provider: "xingzhen"}, true, nil
	case strings.HasPrefix(lower, "xingzhen:"):
		game := strings.TrimSpace(value[len("xingzhen:"):])
		if game == "" {
			return remoteInputSpec{}, false, fmt.Errorf("xingzhen source is missing a game id")
		}
		return remoteInputSpec{kind: remoteInputXingzhenGame, raw: value, gameID: game, provider: "xingzhen"}, true, nil
	}

	if !looksLikeURL(value) {
		return remoteInputSpec{}, false, nil
	}

	u, err := url.Parse(value)
	if err != nil {
		return remoteInputSpec{}, false, err
	}
	host := strings.ToLower(u.Hostname())
	path := u.EscapedPath()
	switch {
	case strings.Contains(host, "online-go.com"):
		if gameID := parseOGSGameIDFromPath(path); gameID != "" {
			return remoteInputSpec{kind: remoteInputOGSGame, raw: value, url: value, gameID: gameID, provider: "ogs"}, true, nil
		}
	case strings.Contains(host, "foxwq.com"):
		if foxGameURLPattern.MatchString(path) {
			return remoteInputSpec{kind: remoteInputFoxGame, raw: value, url: value, provider: "fox"}, true, nil
		}
	case strings.Contains(host, "19x19.com"):
		if gameID := xingzhenGameIDFromPath(path); gameID != "" {
			return remoteInputSpec{kind: remoteInputXingzhenGame, raw: value, url: value, gameID: gameID, provider: "xingzhen"}, true, nil
		}
	}

	if strings.HasSuffix(strings.ToLower(path), ".sgf") {
		return remoteInputSpec{kind: remoteInputDirectSGF, raw: value, url: value, provider: "generic"}, true, nil
	}

	return remoteInputSpec{}, false, nil
}

func fetchRemoteSGFs(spec remoteInputSpec, settings sgfDownloadSettings) ([]sgfDownloadResult, error) {
	switch spec.kind {
	case remoteInputOGSGame:
		file, err := fetchOGSGameSGF(spec, settings)
		if err != nil {
			return nil, err
		}
		return []sgfDownloadResult{file}, nil
	case remoteInputOGSUser:
		return fetchOGSUserSGFs(spec, settings)
	case remoteInputFoxUser:
		return fetchFoxUserSGFs(spec, settings)
	case remoteInputFoxGame:
		file, err := fetchFoxGameSGF(spec, settings)
		if err != nil {
			return nil, err
		}
		return []sgfDownloadResult{file}, nil
	case remoteInputXingzhenUser:
		return fetchXingzhenUserSGFs(spec, settings)
	case remoteInputXingzhenGame:
		file, err := fetchXingzhenGameSGF(spec, settings)
		if err != nil {
			return nil, err
		}
		return []sgfDownloadResult{file}, nil
	case remoteInputDirectSGF:
		file, err := fetchDirectSGF(spec.url, settings)
		if err != nil {
			return nil, err
		}
		return []sgfDownloadResult{file}, nil
	default:
		return nil, fmt.Errorf("unsupported remote input: %s", spec.raw)
	}
}

func fetchOGSGameSGF(spec remoteInputSpec, settings sgfDownloadSettings) (sgfDownloadResult, error) {
	gameID := spec.gameID
	if gameID == "" {
		gameID = parseOGSGameIDFromPath(spec.url)
	}
	if gameID == "" {
		return sgfDownloadResult{}, fmt.Errorf("could not determine OGS game id from %q", spec.raw)
	}

	targetURL := strings.TrimRight(settings.ogsBaseURL, "/") + "/api/v1/games/" + gameID + "/sgf"
	body, headers, err := fetchURLBytes(settings.client, targetURL, settings.cookie)
	if err != nil {
		return sgfDownloadResult{}, err
	}

	filename := filenameFromDisposition(headers.Get("Content-Disposition"))
	if filename == "" {
		filename = "ogs-" + gameID + ".sgf"
	}
	return sgfDownloadResult{
		filename: ensureSGFSuffix(filename),
		data:     body,
	}, nil
}

func fetchOGSUserSGFs(spec remoteInputSpec, settings sgfDownloadSettings) ([]sgfDownloadResult, error) {
	playerID, err := resolveOGSPlayerID(spec.user, settings)
	if err != nil {
		return nil, err
	}

	gameIDs, err := listOGSPlayerGameIDs(playerID, settings.limit, settings)
	if err != nil {
		return nil, err
	}
	if len(gameIDs) == 0 {
		return nil, nil
	}

	type downloadJob struct {
		index  int
		gameID int
	}
	type downloadResult struct {
		index int
		file  sgfDownloadResult
		err   error
	}

	workerCount := minInt(len(gameIDs), maxDownloadWorkers)
	jobs := make(chan downloadJob, len(gameIDs))
	resultsCh := make(chan downloadResult, len(gameIDs))
	for worker := 0; worker < workerCount; worker++ {
		go func() {
			for job := range jobs {
				file, err := fetchOGSGameSGF(remoteInputSpec{
					kind:     remoteInputOGSGame,
					gameID:   strconv.Itoa(job.gameID),
					provider: "ogs",
				}, settings)
				resultsCh <- downloadResult{index: job.index, file: file, err: err}
			}
		}()
	}
	for i, gameID := range gameIDs {
		jobs <- downloadJob{index: i, gameID: gameID}
	}
	close(jobs)

	results := make([]sgfDownloadResult, len(gameIDs))
	for completed := 0; completed < len(gameIDs); completed++ {
		result := <-resultsCh
		fmt.Fprintf(os.Stdout, "\rDownloading OGS SGFs: %d/%d", completed+1, len(gameIDs))
		if result.err != nil {
			fmt.Fprintln(os.Stdout)
			return nil, result.err
		}
		results[result.index] = result.file
	}
	fmt.Fprintln(os.Stdout)
	return results, nil
}

func resolveOGSPlayerID(user string, settings sgfDownloadSettings) (int, error) {
	if n, err := strconv.Atoi(user); err == nil && n > 0 {
		return n, nil
	}

	endpoint := strings.TrimRight(settings.ogsBaseURL, "/") + "/api/v1/players/?username=" + url.QueryEscape(user)
	body, _, err := fetchURLBytes(settings.client, endpoint, settings.cookie)
	if err != nil {
		return 0, err
	}
	var resp ogsPlayerLookupResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, err
	}
	if len(resp.Results) == 0 {
		return 0, fmt.Errorf("could not find OGS user %q", user)
	}
	return resp.Results[0].ID, nil
}

func listOGSPlayerGameIDs(playerID, limit int, settings sgfDownloadSettings) ([]int, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("download limit must be positive")
	}

	pageURL := fmt.Sprintf("%s/api/v1/players/%d/games?ordering=-ended", strings.TrimRight(settings.ogsBaseURL, "/"), playerID)
	gameIDs := make([]int, 0, limit)
	seen := map[int]bool{}
	for pageURL != "" && len(gameIDs) < limit {
		body, _, err := fetchURLBytes(settings.client, pageURL, settings.cookie)
		if err != nil {
			return nil, err
		}
		var resp ogsPlayerGamesResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		for _, game := range resp.Results {
			if game.ID <= 0 || seen[game.ID] {
				continue
			}
			gameIDs = append(gameIDs, game.ID)
			seen[game.ID] = true
			if len(gameIDs) >= limit {
				break
			}
		}
		pageURL = strings.TrimSpace(resp.Next)
	}
	return gameIDs, nil
}

func fetchFoxGameSGF(spec remoteInputSpec, settings sgfDownloadSettings) (sgfDownloadResult, error) {
	gameID := strings.TrimSpace(spec.gameID)
	if gameID == "" && spec.url != "" {
		gameID = foxGameIDFromURL(spec.url)
	}
	if gameID == "" {
		return sgfDownloadResult{}, fmt.Errorf("could not determine Fox game id from %q", spec.raw)
	}
	sgfText, err := fetchFoxChessSGF(settings, gameID)
	if err != nil {
		return sgfDownloadResult{}, err
	}
	return sgfDownloadResult{
		filename: ensureSGFSuffix(sanitizeFilename("fox-" + gameID)),
		data:     []byte(sgfText),
		meta:     map[string]string{"provider": "fox", "gameId": gameID},
	}, nil
}

func fetchFoxUserSGFs(spec remoteInputSpec, settings sgfDownloadSettings) ([]sgfDownloadResult, error) {
	player, err := resolveFoxPlayer(spec.user, settings)
	if err != nil {
		return nil, err
	}
	entries, err := listFoxPlayerChess(player.UID, settings)
	if err != nil {
		return nil, err
	}
	if settings.limit > 0 && len(entries) > settings.limit {
		entries = entries[:settings.limit]
	}
	if len(entries) == 0 {
		return nil, nil
	}

	type downloadJob struct {
		index int
		chess foxChessEntry
	}
	type downloadResult struct {
		index int
		file  sgfDownloadResult
		err   error
	}

	workerCount := minInt(len(entries), maxDownloadWorkers)
	jobs := make(chan downloadJob, len(entries))
	resultsCh := make(chan downloadResult, len(entries))
	for worker := 0; worker < workerCount; worker++ {
		go func() {
			for job := range jobs {
				file, err := fetchFoxGameSGF(remoteInputSpec{
					kind:     remoteInputFoxGame,
					gameID:   job.chess.ChessID,
					provider: "fox",
				}, settings)
				if err == nil {
					file.filename = ensureSGFSuffix(sanitizeFilename(foxGameFilename(job.chess)))
					file.meta = foxEntryMeta(job.chess, player)
				}
				resultsCh <- downloadResult{index: job.index, file: file, err: err}
			}
		}()
	}
	for i, entry := range entries {
		jobs <- downloadJob{index: i, chess: entry}
	}
	close(jobs)

	results := make([]sgfDownloadResult, len(entries))
	for completed := 0; completed < len(entries); completed++ {
		result := <-resultsCh
		fmt.Fprintf(os.Stdout, "\rDownloading Fox SGFs: %d/%d", completed+1, len(entries))
		if result.err != nil {
			fmt.Fprintln(os.Stdout)
			return nil, result.err
		}
		results[result.index] = result.file
	}
	fmt.Fprintln(os.Stdout)
	return results, nil
}

func fetchFoxChessSGF(settings sgfDownloadSettings, chessID string) (string, error) {
	endpoint := strings.TrimRight(settings.foxH5BaseURL, "/") +
		"/yehuDiamond/chessbook_local/YHWQFetchChess?chessid=" + url.QueryEscape(chessID)
	body, _, err := fetchURLBytes(settings.client, endpoint, settings.cookie)
	if err != nil {
		return "", err
	}
	var resp foxChessResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", err
	}
	if resp.Result != 0 || strings.TrimSpace(resp.Chess) == "" {
		return "", fmt.Errorf("Fox chess %s did not return SGF (result %d)", chessID, resp.Result)
	}
	return normalizeFoxSGF(strings.TrimSpace(resp.Chess)), nil
}

var foxKomiPattern = regexp.MustCompile(`KM\[([0-9]+(?:\.[0-9]+)?)\]`)

// Fox stores komi multiplied by 50 (7.5 points is KM[375]); KataGo only accepts
// a half-integer komi, so rewrite it at the download boundary.
func normalizeFoxSGF(sgfText string) string {
	return foxKomiPattern.ReplaceAllStringFunc(sgfText, func(match string) string {
		raw := foxKomiPattern.FindStringSubmatch(match)[1]
		value, err := strconv.ParseFloat(raw, 64)
		// Real komi is a small half-integer; a whole value >= 25 is Fox's x50 encoding.
		if err != nil || value < 25 || value != math.Trunc(value) {
			return match
		}
		komi := value / 50
		return "KM[" + strconv.FormatFloat(komi, 'f', -1, 64) + "]"
	})
}

func resolveFoxPlayer(user string, settings sgfDownloadSettings) (foxPlayerInfo, error) {
	if n, err := strconv.Atoi(user); err == nil && n > 0 {
		return foxPlayerInfo{UID: n, Username: user}, nil
	}

	endpoint := strings.TrimRight(settings.foxH5BaseURL, "/") +
		"/getFechInfo/wxnseed/txwq_fetch_personal_info?srcuid=0&dstuid=0&dstuin=0&accounttype=0&clienttype=0&username=" +
		url.QueryEscape(user)
	body, _, err := fetchURLBytes(settings.client, endpoint, settings.cookie)
	if err != nil {
		return foxPlayerInfo{}, err
	}
	var info foxPlayerInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return foxPlayerInfo{}, err
	}
	if info.Result != 0 || info.UID <= 0 {
		return foxPlayerInfo{}, fmt.Errorf("could not find Fox user %q", user)
	}
	if info.Username == "" {
		info.Username = user
	}
	return info, nil
}

func listFoxPlayerChess(uid int, settings sgfDownloadSettings) ([]foxChessEntry, error) {
	// type=1 returns the user's own game records, newest first, one page of ~100.
	endpoint := strings.TrimRight(settings.foxH5BaseURL, "/") +
		"/yehuDiamond/chessbook_local/YHWQFetchChessList?type=1&uid=" + strconv.Itoa(uid)
	body, _, err := fetchURLBytes(settings.client, endpoint, settings.cookie)
	if err != nil {
		return nil, err
	}
	var resp foxChessListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if resp.Result != 0 {
		return nil, fmt.Errorf("Fox did not return a chess list for uid %d (result %d)", uid, resp.Result)
	}
	entries := make([]foxChessEntry, 0, len(resp.ChessList))
	for _, entry := range resp.ChessList {
		if strings.TrimSpace(entry.ChessID) == "" || entry.BoardSize <= 0 {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func foxGameFilename(entry foxChessEntry) string {
	label := entry.Title
	if strings.TrimSpace(label) == "" {
		label = entry.BlackNick + "-vs-" + entry.WhiteNick
	}
	return fmt.Sprintf("%s-%s", strings.TrimSpace(label), entry.ChessID)
}

func foxEntryMeta(entry foxChessEntry, player foxPlayerInfo) map[string]string {
	return map[string]string{
		"provider":     "fox",
		"gameId":       entry.ChessID,
		"black":        entry.BlackNick,
		"white":        entry.WhiteNick,
		"blackId":      strconv.Itoa(entry.BlackUID),
		"whiteId":      strconv.Itoa(entry.WhiteUID),
		"blackDan":     strconv.Itoa(entry.BlackDan),
		"whiteDan":     strconv.Itoa(entry.WhiteDan),
		"winner":       strconv.Itoa(entry.Winner),
		"startTime":    entry.StartTime,
		"endTime":      entry.EndTime,
		"moveNum":      strconv.Itoa(entry.MoveNum),
		"boardSize":    strconv.Itoa(entry.BoardSize),
		"handicap":     strconv.Itoa(entry.Handicap),
		"professional": strconv.Itoa(entry.Professional),
		"title":        entry.Title,
		"playerUid":    strconv.Itoa(player.UID),
		"playerName":   player.Username,
	}
}

func fetchXingzhenGameSGF(spec remoteInputSpec, settings sgfDownloadSettings) (sgfDownloadResult, error) {
	gameID := strings.TrimSpace(spec.gameID)
	if gameID == "" {
		return sgfDownloadResult{}, fmt.Errorf("could not determine Xingzhen game id from %q", spec.raw)
	}
	sgfText, err := fetchXingzhenSGF(settings, gameID)
	if err != nil {
		return sgfDownloadResult{}, err
	}
	return sgfDownloadResult{
		filename: ensureSGFSuffix(sanitizeFilename("xingzhen-" + gameID)),
		data:     []byte(sgfText),
		meta:     map[string]string{"provider": "xingzhen", "gameId": gameID},
	}, nil
}

func fetchXingzhenUserSGFs(spec remoteInputSpec, settings sgfDownloadSettings) ([]sgfDownloadResult, error) {
	code := strings.TrimSpace(spec.user)
	entries, err := listXingzhenUserGames(code, settings.limit, settings)
	if err != nil {
		return nil, err
	}
	if settings.limit > 0 && len(entries) > settings.limit {
		entries = entries[:settings.limit]
	}
	if len(entries) == 0 {
		return nil, nil
	}

	type downloadJob struct {
		index int
		game  xingzhenGameEntry
	}
	type downloadResult struct {
		index int
		file  sgfDownloadResult
		err   error
	}

	workerCount := minInt(len(entries), maxDownloadWorkers)
	jobs := make(chan downloadJob, len(entries))
	resultsCh := make(chan downloadResult, len(entries))
	for worker := 0; worker < workerCount; worker++ {
		go func() {
			for job := range jobs {
				file, err := fetchXingzhenGameSGF(remoteInputSpec{
					kind:     remoteInputXingzhenGame,
					gameID:   strconv.FormatInt(job.game.ID, 10),
					provider: "xingzhen",
				}, settings)
				if err == nil {
					file.filename = ensureSGFSuffix(sanitizeFilename(xingzhenGameFilename(job.game)))
					file.meta = xingzhenEntryMeta(job.game, code)
				}
				resultsCh <- downloadResult{index: job.index, file: file, err: err}
			}
		}()
	}
	for i, entry := range entries {
		jobs <- downloadJob{index: i, game: entry}
	}
	close(jobs)

	results := make([]sgfDownloadResult, len(entries))
	for completed := 0; completed < len(entries); completed++ {
		result := <-resultsCh
		fmt.Fprintf(os.Stdout, "\rDownloading Xingzhen SGFs: %d/%d", completed+1, len(entries))
		if result.err != nil {
			fmt.Fprintln(os.Stdout)
			return nil, result.err
		}
		results[result.index] = result.file
	}
	fmt.Fprintln(os.Stdout)
	return results, nil
}

// listXingzhenUserGames returns the player's games against people and against
// the Xingzhen engine, newest first. Uploaded records (`game_type=1`) and
// training (`game_type=5`) stay out: they are not rated games.
func listXingzhenUserGames(code string, limit int, settings sgfDownloadSettings) ([]xingzhenGameEntry, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, fmt.Errorf("xingzhen-user source is missing a user code")
	}
	if limit <= 0 {
		return nil, fmt.Errorf("download limit must be positive")
	}

	seen := map[int64]bool{}
	entries := make([]xingzhenGameEntry, 0, limit)
	for _, gameType := range []string{"8", "0"} {
		endpoint := fmt.Sprintf("%s/api/engine/games/user_code/%s?page=0&size=%d&game_type=%s",
			strings.TrimRight(settings.xingzhenBaseURL, "/"), url.PathEscape(code), limit, gameType)
		body, err := fetchXingzhenJSON(settings, http.MethodGet, endpoint)
		if err != nil {
			return nil, err
		}
		var resp xingzhenGameListResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		if resp.Code != "0" {
			return nil, fmt.Errorf("Xingzhen did not return games for %s (code %s %s)", code, resp.Code, strings.TrimSpace(resp.Msg))
		}
		for _, entry := range resp.Data.GameMetaList {
			if entry.ID <= 0 || entry.BoardSize <= 0 || seen[entry.ID] {
				continue
			}
			if strings.TrimSpace(entry.BlackCode) != code && strings.TrimSpace(entry.WhiteCode) != code {
				continue
			}
			seen[entry.ID] = true
			entries = append(entries, entry)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].EndTime.localStamp() > entries[j].EndTime.localStamp()
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

func fetchXingzhenSGF(settings sgfDownloadSettings, gameID string) (string, error) {
	endpoint := strings.TrimRight(settings.xingzhenBaseURL, "/") +
		"/api/engine/games/shared/" + url.PathEscape(gameID)
	body, err := fetchXingzhenJSON(settings, http.MethodPost, endpoint)
	if err != nil {
		return "", err
	}
	var resp xingzhenSGFResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", err
	}
	if resp.Code != "0" || strings.TrimSpace(resp.Data.SGF) == "" {
		return "", fmt.Errorf("Xingzhen game %s did not return an SGF (code %s %s)", gameID, resp.Code, strings.TrimSpace(resp.Msg))
	}
	return normalizeXingzhenSGF(strings.TrimSpace(resp.Data.SGF)), nil
}

// fetchXingzhenJSON calls the public API, which accepts a fixed Basic
// credential but no per-user login.
func fetchXingzhenJSON(settings sgfDownloadSettings, method, targetURL string) ([]byte, error) {
	client := settings.client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequest(method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultDownloadUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(xingzhenBasicAuth)))
	if strings.TrimSpace(settings.cookie) != "" {
		req.Header.Set("Cookie", settings.cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("download failed for %s: %s %s", targetURL, resp.Status, strings.TrimSpace(string(body)))
	}
	return io.ReadAll(resp.Body)
}

var (
	xingzhenMovePattern = regexp.MustCompile(`;([BW])\[([^\]]*)\]`)
	xingzhenRulePattern = regexp.MustCompile(`RU\[`)
	xingzhenPLPattern   = regexp.MustCompile(`PL\[([BW])\]`)
	xingzhenABPattern   = regexp.MustCompile(`AB\[`)
)

// normalizeXingzhenSGF makes the exported record analyzable.
//
// Two defects need fixing at the download boundary:
//  1. Older exports omit RU, which KataGo refuses; the site only offers
//     Chinese rules, so `RU[chinese]` is exact rather than a guess.
//  2. The export lists move colours inverted relative to the board the site
//     shows. The root `PL[]`/`AB[]` says who moves first, so when the first
//     move disagrees every move colour is swapped. Verified against the site's
//     capture counts, which match only the swapped replay.
func normalizeXingzhenSGF(sgfText string) string {
	firstSemi := strings.Index(sgfText, ";")
	if firstSemi < 0 {
		return sgfText
	}
	rootEnd := len(sgfText)
	if next := strings.Index(sgfText[firstSemi+1:], ";"); next >= 0 {
		rootEnd = firstSemi + 1 + next
	}
	if !xingzhenRulePattern.MatchString(sgfText[:rootEnd]) {
		sgfText = sgfText[:firstSemi+1] + "RU[chinese]" + sgfText[firstSemi+1:]
		rootEnd += len("RU[chinese]")
	}

	root := sgfText[:rootEnd]
	want := "B"
	if xingzhenABPattern.MatchString(root) {
		want = "W"
	} else if match := xingzhenPLPattern.FindStringSubmatch(root); len(match) == 2 {
		want = match[1]
	}

	first := xingzhenMovePattern.FindStringSubmatch(sgfText)
	if len(first) != 3 || first[1] == want {
		return sgfText
	}
	return xingzhenMovePattern.ReplaceAllStringFunc(sgfText, func(match string) string {
		parts := xingzhenMovePattern.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		if parts[1] == "B" {
			return ";W[" + parts[2] + "]"
		}
		return ";B[" + parts[2] + "]"
	})
}

func xingzhenGameFilename(entry xingzhenGameEntry) string {
	label := strings.TrimSpace(entry.BlackName) + "-vs-" + strings.TrimSpace(entry.WhiteName)
	return fmt.Sprintf("%s-%d", label, entry.ID)
}

func (t xingzhenGameTime) localStamp() string {
	if t.Date.Year == 0 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d",
		t.Date.Year, t.Date.Month, t.Date.Day, t.Time.Hour, t.Time.Minute, t.Time.Second)
}

func xingzhenEntryMeta(entry xingzhenGameEntry, playerCode string) map[string]string {
	return map[string]string{
		"provider":     "xingzhen",
		"gameId":       strconv.FormatInt(entry.ID, 10),
		"black":        entry.BlackName,
		"white":        entry.WhiteName,
		"blackId":      entry.BlackCode,
		"whiteId":      entry.WhiteCode,
		"blackLevel":   strconv.Itoa(entry.BlackLevel),
		"whiteLevel":   strconv.Itoa(entry.WhiteLevel),
		"result":       entry.GameResult,
		"startTime":    entry.CreateTime.localStamp(),
		"endTime":      entry.EndTime.localStamp(),
		"moveNum":      strconv.Itoa(entry.MoveNum),
		"boardSize":    strconv.Itoa(entry.BoardSize),
		"rule":         entry.Rule,
		"komi":         strconv.FormatFloat(entry.Komi, 'f', -1, 64),
		"handicap":     strconv.Itoa(entry.Handicap),
		"gameName":     entry.GameName,
		"gameType":     entry.GameType,
		// Human games use game type 8x; 0x marks a game against the engine.
		"engine":       strconv.FormatBool(strings.HasPrefix(entry.GameType, "0")),
		"playerCode":   playerCode,
	}
}

func fetchDirectSGF(targetURL string, settings sgfDownloadSettings) (sgfDownloadResult, error) {
	body, headers, err := fetchURLBytes(settings.client, targetURL, settings.cookie)
	if err != nil {
		return sgfDownloadResult{}, err
	}
	filename := filenameFromDisposition(headers.Get("Content-Disposition"))
	if filename == "" {
		if parsed, err := url.Parse(targetURL); err == nil {
			filename = filepath.Base(parsed.Path)
		}
	}
	if filename == "" || filename == "." || filename == "/" {
		filename = "downloaded.sgf"
	}
	return sgfDownloadResult{
		filename: ensureSGFSuffix(filename),
		data:     body,
	}, nil
}

func fetchURLBytes(client *http.Client, targetURL, cookie string) ([]byte, http.Header, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", defaultDownloadUserAgent)
	if strings.TrimSpace(cookie) != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, nil, fmt.Errorf("download failed for %s: %s %s", targetURL, resp.Status, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return body, resp.Header.Clone(), nil
}

func extractFoxSGF(htmlText string) (string, error) {
	marker := `id="player-container">`
	start := strings.Index(htmlText, marker)
	if start < 0 {
		return "", fmt.Errorf("could not locate Fox qipu SGF block")
	}
	start += len(marker)
	rest := htmlText[start:]
	end := strings.Index(strings.ToLower(rest), "</div>")
	if end < 0 {
		return "", fmt.Errorf("could not find end of Fox qipu SGF block")
	}
	sgf := strings.TrimSpace(html.UnescapeString(rest[:end]))
	if !strings.HasPrefix(sgf, "(;") {
		return "", fmt.Errorf("Fox qipu page did not contain SGF content")
	}
	return sgf, nil
}

func extractFoxTitle(htmlText string) string {
	match := foxTitlePattern.FindStringSubmatch(htmlText)
	if len(match) != 2 {
		return ""
	}
	title := strings.TrimSpace(html.UnescapeString(match[1]))
	title = strings.TrimSuffix(title, "-野狐围棋")
	title = strings.TrimSpace(title)
	return title
}

func parseOGSGameIDFromPath(path string) string {
	if match := ogsGameURLPattern.FindStringSubmatch(path); len(match) == 2 {
		return match[1]
	}
	if match := ogsAPIURLPattern.FindStringSubmatch(path); len(match) >= 2 {
		return match[1]
	}
	return ""
}

func foxGameIDFromURL(targetURL string) string {
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return ""
	}
	match := foxGameURLPattern.FindStringSubmatch(parsed.EscapedPath())
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func foxGamePageURL(baseURL, pageID string) string {
	return strings.TrimRight(baseURL, "/") + "/qipu/newlist/id/" + pageID + ".html"
}

func xingzhenGameIDFromPath(path string) string {
	match := xingzhenGameURLPattern.FindStringSubmatch(path)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func filenameFromDisposition(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	if name := strings.TrimSpace(params["filename"]); name != "" {
		return name
	}
	if name := strings.TrimSpace(params["filename*"]); name != "" {
		if idx := strings.LastIndex(name, "''"); idx >= 0 && idx+2 < len(name) {
			if decoded, err := url.QueryUnescape(name[idx+2:]); err == nil {
				return decoded
			}
		}
		return name
	}
	return ""
}

func ensureSGFSuffix(name string) string {
	name = sanitizeFilename(name)
	if !strings.HasSuffix(strings.ToLower(name), ".sgf") {
		name += ".sgf"
	}
	return name
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".sgf")
	name = strings.ReplaceAll(name, "/", "-")
	name = strings.ReplaceAll(name, "\\", "-")
	name = strings.ReplaceAll(name, ":", "-")
	name = strings.ReplaceAll(name, "\n", " ")
	name = strings.ReplaceAll(name, "\r", " ")
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return "game"
	}

	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.', r == '_', r == '-', r == ' ', r > 127:
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	safe := strings.Trim(strings.ReplaceAll(b.String(), " ", "-"), "-.")
	if safe == "" {
		return "game"
	}
	return safe
}

func looksLikeURL(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func planDownloadOutputs(output string, results []sgfDownloadResult) ([]sgfDownloadOutput, error) {
	if len(results) == 0 {
		return nil, fmt.Errorf("no SGFs were downloaded")
	}

	if len(results) == 1 && !isDirectoryPathHint(output) {
		return []sgfDownloadOutput{{
			path: output,
			data: results[0].data,
			meta: results[0].meta,
		}}, nil
	}

	if info, err := os.Stat(output); err == nil && !info.IsDir() && len(results) > 1 {
		return nil, fmt.Errorf("output path %q must be a directory when downloading multiple SGFs", output)
	}
	if err := os.MkdirAll(output, 0o755); err != nil {
		return nil, err
	}

	outputs := make([]sgfDownloadOutput, 0, len(results))
	for _, result := range results {
		outputs = append(outputs, sgfDownloadOutput{
			path: filepath.Join(output, ensureSGFSuffix(result.filename)),
			data: result.data,
			meta: result.meta,
		})
	}
	return outputs, nil
}

func isDirectoryPathHint(path string) bool {
	if strings.HasSuffix(path, string(os.PathSeparator)) {
		return true
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return true
	}
	return false
}
