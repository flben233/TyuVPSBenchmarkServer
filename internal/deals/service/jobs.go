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
	common.RegisterCronJob(time.Minute, collectDeals)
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

func collectDeals() {
	if scheduled == nil || len(scheduled.settings.Sources) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	scheduled.Collect(ctx, time.Now())
}

func publishDeals() {
	if scheduled == nil || len(scheduled.settings.Sources) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := scheduled.ProcessDaily(ctx, time.Now()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("deals daily batch: %v", err)
	}
}
