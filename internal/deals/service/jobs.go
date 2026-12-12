package service

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
)

var scheduled *Pipeline

func init() {
	common.RegisterDBInitializer(InitializeDeals)
	common.RegisterCronJob(time.Minute, recheckDeals)
	common.RegisterCronJob(time.Minute, publishDeals)
}

func InitializeDeals(_ string) error {
	settings := Settings{}
	enabled, _ := strconv.ParseBool(os.Getenv("DEALS_ENABLED"))
	modelURL := ""
	if enabled {
		loaded, err := LoadSettings(os.Getenv("DEALS_SOURCES_PATH"))
		if err != nil {
			log.Printf("deals disabled: %v", err)
		} else {
			settings = loaded
			modelURL = firstText(strings.TrimSpace(os.Getenv("DEALS_LLM_URL")), config.Get().LLMBackendURL)
		}
	}
	pipeline, err := Open(common.GetDB(), settings, modelURL, os.Getenv("DEALS_INTERNAL_TOKEN"), nil)
	if err == nil {
		scheduled = pipeline
	}
	return err
}

func recheckDeals() {
	if scheduled == nil || len(scheduled.settings.Sources) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := scheduled.Recheck(ctx, time.Now().UTC()); err != nil {
		log.Printf("deals recheck: %v", err)
	}
}

func publishDeals() {
	if scheduled == nil || len(scheduled.settings.Sources) == 0 {
		return
	}
	collect, cancelCollect := context.WithTimeout(context.Background(), 4*time.Minute)
	scheduled.Collect(collect, time.Now())
	cancelCollect()
	// Keep slow model rounds off the source polling ticker. Publish's TryLock
	// ensures only one worker is active, even if the next tick arrives early.
	go func(p *Pipeline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := p.Publish(ctx, time.Now()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("deals update: %v", err)
		}
	}(scheduled)
}
