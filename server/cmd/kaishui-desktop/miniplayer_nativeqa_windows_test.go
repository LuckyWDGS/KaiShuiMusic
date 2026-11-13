//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/app"
	"github.com/jchv/go-webview2"
)

// This opt-in executable uses the real desktop pages and native mini host.
// Ordinary go test never opens a WebView or changes a user's music library.
// Build with: go test -c -o ../../../dist/playback-qa/KaiShuiMiniQA.exe .
// Supply native-input-config.json alongside the executable, then launch it.
func TestMain(m *testing.M) {
	executable, _ := os.Executable()
	if strings.EqualFold(filepath.Base(executable), "KaiShuiMiniQA.exe") {
		if err := runNativeMiniQA(filepath.Dir(executable)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func runNativeMiniQA(directory string) error {
	var config struct {
		DataDir string          `json:"data_dir"`
		Queue   json.RawMessage `json:"queue"`
	}
	data, err := os.ReadFile(filepath.Join(directory, "native-input-config.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return err
	}
	if config.DataDir == "" || len(config.Queue) == 0 {
		return fmt.Errorf("QA requires an isolated data directory and queue")
	}
	// A local debugging port is present only in this opt-in test executable.
	if err := os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "--remote-debugging-port=18996"); err != nil {
		return err
	}
	url, err := app.Start(app.Options{Addr: "127.0.0.1:18995", DataDir: config.DataDir})
	if err != nil {
		return err
	}
	w := webview2.NewWithOptions(webview2.WebViewOptions{AutoFocus: true, Debug: true,
		WindowOptions: webview2.WindowOptions{Title: "开水音乐 输入验证", Width: 1100, Height: 720, Center: true},
	})
	if w == nil {
		return fmt.Errorf("WebView2 QA creation failed")
	}
	defer w.Destroy()
	hwnd := uintptr(w.Window())
	makeFrameless(hwnd)
	quitting = true // Closing the isolated test window exits this test process.
	mini := newMiniPlayer(w, hwnd, url)
	defer mini.Destroy()
	bindWindowControls(w, hwnd, mini)
	w.Init(fmt.Sprintf(`localStorage.setItem('kaishui.player',JSON.stringify({queue:%s,index:0,context:'list',mode:'list',volume:0,muted:true}));localStorage.setItem('kaishui.miniPlayer','1');`, config.Queue))
	w.Init(`window.__qaAudio=[];window.__qaPlaying=[];const QAAudio=window.Audio;window.Audio=new Proxy(QAAudio,{construct(target,args){const audio=new target(...args);window.__qaAudio.push(audio);audio.addEventListener('playing',()=>window.__qaPlaying.push({src:audio.currentSrc,duration:audio.duration,at:performance.now()}));return audio;}});`)
	w.Navigate(url + "/settings?platform=pc")
	w.Run()
	return nil
}
