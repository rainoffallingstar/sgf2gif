package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseRemoteInputSpec(t *testing.T) {
	tests := []struct {
		input    string
		wantKind remoteInputKind
		wantID   string
		wantUser string
		wantOK   bool
	}{
		{input: "ogs:85130272", wantKind: remoteInputOGSGame, wantID: "85130272", wantOK: true},
		{input: "ogs-user:rainoffallingstar1234", wantKind: remoteInputOGSUser, wantUser: "rainoffallingstar1234", wantOK: true},
		{input: "https://online-go.com/game/85130272", wantKind: remoteInputOGSGame, wantID: "85130272", wantOK: true},
		{input: "https://online-go.com/api/v1/games/85130272/sgf", wantKind: remoteInputOGSGame, wantID: "85130272", wantOK: true},
		{input: "https://www.foxwq.com/qipu/newlist/id/2026031862241631.html", wantKind: remoteInputFoxGame, wantOK: true},
		{input: "xingzhen-user:68917272", wantKind: remoteInputXingzhenUser, wantUser: "68917272", wantOK: true},
		{input: "xingzhen:93826513", wantKind: remoteInputXingzhenGame, wantID: "93826513", wantOK: true},
		{input: "https://www.19x19.com/app/dark/zh/sgf/93826513", wantKind: remoteInputXingzhenGame, wantID: "93826513", wantOK: true},
		{input: "https://example.com/game.sgf", wantKind: remoteInputDirectSGF, wantOK: true},
		{input: "local-file.sgf", wantKind: remoteInputUnknown, wantOK: false},
	}

	for _, tt := range tests {
		spec, ok, err := parseRemoteInputSpec(tt.input)
		if err != nil {
			t.Fatalf("parseRemoteInputSpec(%q) returned error: %v", tt.input, err)
		}
		if ok != tt.wantOK {
			t.Fatalf("parseRemoteInputSpec(%q) ok=%v, want %v", tt.input, ok, tt.wantOK)
		}
		if !ok {
			continue
		}
		if spec.kind != tt.wantKind {
			t.Fatalf("parseRemoteInputSpec(%q) kind=%v, want %v", tt.input, spec.kind, tt.wantKind)
		}
		if spec.gameID != tt.wantID {
			t.Fatalf("parseRemoteInputSpec(%q) gameID=%q, want %q", tt.input, spec.gameID, tt.wantID)
		}
		if spec.user != tt.wantUser {
			t.Fatalf("parseRemoteInputSpec(%q) user=%q, want %q", tt.input, spec.user, tt.wantUser)
		}
	}
}

func TestExtractFoxSGF(t *testing.T) {
	htmlText := `
		<html>
		<title>示例对局-野狐围棋</title>
		<div class="panel-body eidogo-player-auto modal-content" id="player-container">
			(;GM[1]FF[4]SZ[19];B[pd];W[dd])
		</div>
		</html>
	`

	sgfText, err := extractFoxSGF(htmlText)
	if err != nil {
		t.Fatalf("extractFoxSGF returned error: %v", err)
	}
	if sgfText != "(;GM[1]FF[4]SZ[19];B[pd];W[dd])" {
		t.Fatalf("unexpected SGF text: %q", sgfText)
	}
}

func TestFetchOGSUserSGFs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/players/" && r.URL.Query().Get("username") == "alice":
			fmt.Fprint(w, `{"count":1,"results":[{"id":42,"username":"alice"}]}`)
		case r.URL.Path == "/api/v1/players/42/games":
			fmt.Fprint(w, `{"next":"","results":[{"id":101},{"id":102},{"id":103}]}`)
		case r.URL.Path == "/api/v1/games/101/sgf":
			w.Header().Set("Content-Disposition", "attachment; filename=alice-101.sgf")
			fmt.Fprint(w, "(;GM[1]FF[4]SZ[19];B[aa])")
		case r.URL.Path == "/api/v1/games/102/sgf":
			w.Header().Set("Content-Disposition", "attachment; filename=alice-102.sgf")
			fmt.Fprint(w, "(;GM[1]FF[4]SZ[19];B[bb])")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	results, err := fetchOGSUserSGFs(remoteInputSpec{
		kind: remoteInputOGSUser,
		user: "alice",
	}, sgfDownloadSettings{
		client:     server.Client(),
		limit:      2,
		ogsBaseURL: server.URL,
		foxBaseURL: defaultFoxBaseURL,
	})
	if err != nil {
		t.Fatalf("fetchOGSUserSGFs returned error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d SGFs, want 2", len(results))
	}
	if results[0].filename != "alice-101.sgf" {
		t.Fatalf("first filename = %q", results[0].filename)
	}
	if !strings.Contains(string(results[1].data), ";B[bb]") {
		t.Fatalf("second SGF data = %q", string(results[1].data))
	}
}

func TestFetchOGSUserSGFsKeepsListOrderUnderConcurrentDownloads(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/players/" && r.URL.Query().Get("username") == "alice":
			fmt.Fprint(w, `{"count":1,"results":[{"id":42,"username":"alice"}]}`)
		case r.URL.Path == "/api/v1/players/42/games":
			fmt.Fprint(w, `{"next":"","results":[{"id":101},{"id":102},{"id":103}]}`)
		case r.URL.Path == "/api/v1/games/101/sgf":
			time.Sleep(40 * time.Millisecond)
			w.Header().Set("Content-Disposition", "attachment; filename=alice-101.sgf")
			fmt.Fprint(w, "(;GM[1]FF[4]SZ[19];B[aa])")
		case r.URL.Path == "/api/v1/games/102/sgf":
			time.Sleep(5 * time.Millisecond)
			w.Header().Set("Content-Disposition", "attachment; filename=alice-102.sgf")
			fmt.Fprint(w, "(;GM[1]FF[4]SZ[19];B[bb])")
		case r.URL.Path == "/api/v1/games/103/sgf":
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("Content-Disposition", "attachment; filename=alice-103.sgf")
			fmt.Fprint(w, "(;GM[1]FF[4]SZ[19];B[cc])")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	results, err := fetchOGSUserSGFs(remoteInputSpec{
		kind: remoteInputOGSUser,
		user: "alice",
	}, sgfDownloadSettings{
		client:     server.Client(),
		limit:      3,
		ogsBaseURL: server.URL,
		foxBaseURL: defaultFoxBaseURL,
	})
	if err != nil {
		t.Fatalf("fetchOGSUserSGFs returned error: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d SGFs, want 3", len(results))
	}
	if results[0].filename != "alice-101.sgf" || results[1].filename != "alice-102.sgf" || results[2].filename != "alice-103.sgf" {
		t.Fatalf("unexpected result order: %#v", results)
	}
}

func TestFetchFoxGameSGF(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/yehuDiamond/chessbook_local/YHWQFetchChess":
			if r.URL.Query().Get("chessid") != "2026031862241631" {
				t.Errorf("chessid = %q", r.URL.Query().Get("chessid"))
			}
			fmt.Fprint(w, `{"result":0,"chessid":"2026031862241631","chess":"(;GM[1]FF[4]SZ[19]KM[375];B[pd];W[dd])"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	result, err := fetchFoxGameSGF(remoteInputSpec{
		kind:   remoteInputFoxGame,
		gameID: "2026031862241631",
	}, sgfDownloadSettings{
		client:       server.Client(),
		limit:        1,
		ogsBaseURL:   defaultOGSBaseURL,
		foxBaseURL:   server.URL,
		foxH5BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("fetchFoxGameSGF returned error: %v", err)
	}
	if result.filename != "fox-2026031862241631.sgf" {
		t.Fatalf("filename = %q, want %q", result.filename, "fox-2026031862241631.sgf")
	}
	if !strings.Contains(string(result.data), ";W[dd]") {
		t.Fatalf("unexpected SGF data: %q", string(result.data))
	}
	if !strings.Contains(string(result.data), "KM[7.5]") {
		t.Fatalf("Fox komi was not normalised: %q", string(result.data))
	}
}

func TestFetchFoxUserSGFs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getFechInfo/wxnseed/txwq_fetch_personal_info":
			fmt.Fprint(w, `{"result":0,"uid":42,"username":"alice"}`)
		case "/yehuDiamond/chessbook_local/YHWQFetchChessList":
			if r.URL.Query().Get("type") != "1" || r.URL.Query().Get("uid") != "42" {
				t.Errorf("unexpected list query: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"result":0,"chesslist":[{"chessid":"9001","blackuid":42,"blacknick":"alice","blackdan":19,"whiteuid":7,"whitenick":"bob","whitedan":19,"starttime":"2026-01-02 03:04:05","boardsize":19},{"chessid":"9002","blackuid":7,"blacknick":"bob","blackdan":19,"whiteuid":42,"whitenick":"alice","whitedan":19,"starttime":"2026-01-01 03:04:05","boardsize":19}]}`)
		case "/yehuDiamond/chessbook_local/YHWQFetchChess":
			fmt.Fprintf(w, `{"result":0,"chessid":%q,"chess":"(;GM[1]FF[4]SZ[19];B[pd])"}`, r.URL.Query().Get("chessid"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	results, err := fetchFoxUserSGFs(remoteInputSpec{kind: remoteInputFoxUser, user: "alice"}, sgfDownloadSettings{
		client:       server.Client(),
		limit:        20,
		ogsBaseURL:   defaultOGSBaseURL,
		foxBaseURL:   server.URL,
		foxH5BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("fetchFoxUserSGFs returned error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d SGFs, want 2", len(results))
	}
	if results[0].filename != "alice-vs-bob-9001.sgf" || results[1].filename != "bob-vs-alice-9002.sgf" {
		t.Fatalf("unexpected result order: %#v", results)
	}
}

func TestNormalizeXingzhenSGF(t *testing.T) {
	// Newer exports can already be oriented correctly and carry RU; leave them alone.
	aligned := `(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];B[pd];W[dp])`
	if got := normalizeXingzhenSGF(aligned); got != aligned {
		t.Fatalf("aligned SGF changed: %q", got)
	}

	// The export lists inverted colours; PL[B] means the first move must be Black.
	inverted := `(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];W[pd];B[dp];W[pp])`
	want := `(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];B[pd];W[dp];B[pp])`
	if got := normalizeXingzhenSGF(inverted); got != want {
		t.Fatalf("inverted SGF not flipped: %q", got)
	}

	// A missing RU is injected inside the root node, and a first Black move is kept.
	noRules := `(;CA[utf8]SZ[19]KM[7.5];B[pd];W[dp])`
	want = `(;RU[chinese]CA[utf8]SZ[19]KM[7.5];B[pd];W[dp])`
	if got := normalizeXingzhenSGF(noRules); got != want {
		t.Fatalf("missing RU not injected: %q", got)
	}

	// Handicap games start with White; AB[] marks that.
	handicap := `(;CA[utf8]SZ[19]RU[chinese]KM[0.5]AB[dd][pd]HA[2];B[pd];W[dp])`
	want = `(;CA[utf8]SZ[19]RU[chinese]KM[0.5]AB[dd][pd]HA[2];W[pd];B[dp])`
	if got := normalizeXingzhenSGF(handicap); got != want {
		t.Fatalf("handicap SGF not flipped to White first: %q", got)
	}
}

func TestFetchXingzhenUserSGFs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Basic ") {
			t.Errorf("missing Basic auth, got %q", got)
		}
		switch {
		case r.URL.Path == "/api/engine/games/user_code/68917272" && r.URL.Query().Get("game_type") == "8":
			fmt.Fprint(w, `{"code":"0","msg":"","data":{"total":2,"gameMetaList":[
				{"id":9001,"pb":"alice","pw":"bob","blackUserCode":"68917272","whiteUserCode":"7","boardSize":19,"moveNum":2,"komi":7.5,"rule":"chinese","gameResult":"B+R","gameType":"82","endTime":{"date":{"year":2026,"month":12,"day":4},"time":{"hour":18,"minute":21,"second":4}}},
				{"id":9002,"pb":"bob","pw":"alice","blackUserCode":"7","whiteUserCode":"68917272","boardSize":19,"moveNum":2,"komi":7.5,"rule":"chinese","gameResult":"W+R","gameType":"82","endTime":{"date":{"year":2026,"month":12,"day":3},"time":{"hour":9,"minute":0,"second":0}}}]}}`)
		case r.URL.Path == "/api/engine/games/user_code/68917272" && r.URL.Query().Get("game_type") == "0":
			fmt.Fprint(w, `{"code":"0","msg":"","data":{"total":1,"gameMetaList":[
				{"id":9003,"pb":"星阵","pw":"alice","blackUserCode":"66661000","whiteUserCode":"68917272","boardSize":19,"moveNum":2,"komi":7.5,"rule":"chinese","gameResult":"W+R","gameType":"02","endTime":{"date":{"year":2026,"month":12,"day":5},"time":{"hour":8,"minute":0,"second":0}}}]}}`)
		case r.URL.Path == "/api/engine/games/shared/9001" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"code":"0","msg":"","data":{"id":9001,"userCode":"68917272","sgf":"(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];W[pd];B[dp])"}}`)
		case r.URL.Path == "/api/engine/games/shared/9002" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"code":"0","msg":"","data":{"id":9002,"userCode":"68917272","sgf":"(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];B[pd];W[dp])"}}`)
		case r.URL.Path == "/api/engine/games/shared/9003" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"code":"0","msg":"","data":{"id":9003,"userCode":"68917272","sgf":"(;CA[utf8]SZ[19]RU[chinese]KM[7.5]PL[B];B[pp];W[dd])"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	results, err := fetchXingzhenUserSGFs(remoteInputSpec{kind: remoteInputXingzhenUser, user: "68917272"},
		sgfDownloadSettings{
			client:          server.Client(),
			limit:           20,
			ogsBaseURL:      defaultOGSBaseURL,
			foxBaseURL:      defaultFoxBaseURL,
			foxH5BaseURL:    defaultFoxH5BaseURL,
			xingzhenBaseURL: server.URL,
		})
	if err != nil {
		t.Fatalf("fetchXingzhenUserSGFs returned error: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d SGFs, want 3", len(results))
	}
	// Merged list is newest first, so the engine game sorts ahead of humans.
	if results[0].filename != "星阵-vs-alice-9003.sgf" {
		t.Fatalf("unexpected result order: %#v", results)
	}
	if results[0].meta["engine"] != "true" || results[2].meta["engine"] != "false" {
		t.Fatalf("engine flag not set: %#v", results[0].meta)
	}
	var human *sgfDownloadResult
	for i := range results {
		if results[i].meta["gameId"] == "9001" {
			human = &results[i]
		}
	}
	if human == nil {
		t.Fatal("missing human game 9001")
	}
	if human.filename != "alice-vs-bob-9001.sgf" {
		t.Fatalf("filename = %q", human.filename)
	}
	if !strings.Contains(string(human.data), ";B[pd];W[dp]") {
		t.Fatalf("first SGF not flipped: %q", string(human.data))
	}
	meta := human.meta
	if meta["provider"] != "xingzhen" || meta["gameId"] != "9001" || meta["endTime"] != "2026-12-04 18:21:04" {
		t.Fatalf("unexpected meta: %#v", meta)
	}
	if meta["blackId"] != "68917272" || meta["whiteId"] != "7" || meta["result"] != "B+R" {
		t.Fatalf("unexpected meta ids: %#v", meta)
	}
}

func TestFetchXingzhenUserSGFsRejectsFailureCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":"6001","msg":"invalid token","data":""}`)
	}))
	defer server.Close()

	_, err := listXingzhenUserGames("68917272", 20, sgfDownloadSettings{
		client: server.Client(), xingzhenBaseURL: server.URL,
	})
	if err == nil {
		t.Fatal("expected an error for a non-zero response code")
	}
}

func TestPlanDownloadOutputs(t *testing.T) {
	single, err := planDownloadOutputs("/tmp/out.sgf", []sgfDownloadResult{{filename: "a.sgf", data: []byte("a")}})
	if err != nil {
		t.Fatalf("planDownloadOutputs single returned error: %v", err)
	}
	if len(single) != 1 || single[0].path != "/tmp/out.sgf" {
		t.Fatalf("unexpected single outputs: %#v", single)
	}

	dir := t.TempDir()
	multi, err := planDownloadOutputs(dir, []sgfDownloadResult{
		{filename: "a.sgf", data: []byte("a")},
		{filename: "b.sgf", data: []byte("b")},
	})
	if err != nil {
		t.Fatalf("planDownloadOutputs multi returned error: %v", err)
	}
	if len(multi) != 2 {
		t.Fatalf("got %d outputs, want 2", len(multi))
	}
	if multi[0].path != filepath.Join(dir, "a.sgf") {
		t.Fatalf("first multi path = %q", multi[0].path)
	}
}

func TestLoadDownloadCookie(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cookie.txt")
	if err := os.WriteFile(path, []byte("sid=123; token=abc\n"), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	cookie, err := loadDownloadCookie(path)
	if err != nil {
		t.Fatalf("loadDownloadCookie returned error: %v", err)
	}
	if cookie != "sid=123; token=abc" {
		t.Fatalf("cookie = %q", cookie)
	}
}

func TestParseArgsAcceptsDownloadFlags(t *testing.T) {
	cookiePath := filepath.Join(t.TempDir(), "cookie.txt")
	if err := os.WriteFile(cookiePath, []byte("sid=xyz"), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	oldArgs := os.Args
	defer func() {
		os.Args = oldArgs
	}()

	os.Args = []string{
		"sgf2gif",
		"--download-sgf",
		"--download-limit", "12",
		"--download-cookie-file", cookiePath,
		"ogs-user:alice",
		"/tmp/out",
	}

	opts, err := parseArgs()
	if err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}
	if !opts.downloadSGF {
		t.Fatal("downloadSGF = false, want true")
	}
	if opts.downloadLimit != 12 {
		t.Fatalf("downloadLimit = %d, want 12", opts.downloadLimit)
	}
	if opts.downloadCookie != "sid=xyz" {
		t.Fatalf("downloadCookie = %q, want %q", opts.downloadCookie, "sid=xyz")
	}
}
