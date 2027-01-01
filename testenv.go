package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"zee/audio"
	"zee/clipboard"
	"zee/encoder"
	"zee/hotkey"
	"zee/log"
)

func runTestMode(wavPath string) {
	audio.DisableBeep()

	// Logging is already initialized (and session_start logged) by run() before
	// it dispatches here; only the shutdown flush is ours.
	defer log.Close()

	clip.copyOnly = os.Getenv("ZEE_TEST_COPY_ONLY") == "1"
	if autoPaste && !clip.copyOnly {
		if err := clipboard.Init(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: paste init failed: %v\n", err)
		}
	}

	fakeCtx, err := audio.NewFakeContext(wavPath, streamEnabled)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading WAV: %v\n", err)
		shutdownModels()
		os.Exit(1)
	}

	capture, err := fakeCtx.NewCapture(nil, audio.CaptureConfig{
		SampleRate: encoder.SampleRate, Channels: encoder.Channels,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating capture: %v\n", err)
		shutdownModels()
		os.Exit(1)
	}
	defer capture.Close()

	fakeCapture := capture.(*audio.FakeCapture)
	hk := hotkey.NewFake()
	recordingDone := make(chan struct{}, 1)

	// Stdin driver in background -- sends hotkey events, handles WAIT/SLEEP/QUIT
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			cmd := strings.TrimSpace(scanner.Text())
			switch cmd {
			case "KEYDOWN":
				hk.SimKeydown()
			case "KEYUP":
				hk.SimKeyup()
			case "WAIT":
				<-recordingDone
			case "WAIT_AUDIO_DONE":
				<-fakeCapture.AudioDone()
			case "QUIT":
				gracefulShutdown()
			default:
				if strings.HasPrefix(cmd, "SLEEP ") {
					if ms, err := strconv.Atoi(cmd[6:]); err == nil {
						time.Sleep(time.Duration(ms) * time.Millisecond)
					}
				}
			}
		}
		gracefulShutdown()
	}()

	// Event loop -- same pattern as run()
	for {
		<-hk.Keydown()
		post, _ := recordingPost()
		done, err := handleRecording(capture, recSession{Stop: hk.Keyup(), SilenceClose: &atomic.Bool{}, Post: post})
		if err != nil {
			log.Errorf("recording error: %v", err)
		}
		if done != nil {
			<-done
		}
		select {
		case recordingDone <- struct{}{}:
		default:
		}
	}
}
