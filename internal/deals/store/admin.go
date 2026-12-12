package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"gorm.io/gorm"
)

func (s *Store) Vendor(ctx context.Context, id string) (model.Vendor, error) {
	var v model.Vendor
	err := s.db.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&v).Error
	return v, err
}

type Overview struct {
	Campaigns []model.Campaign
	Merchants []model.Vendor
	Sources   []model.SourceProgress
	Pending   map[string]int64
	Audit     []model.Audit
}

func (s *Store) Vendors(ctx context.Context) ([]model.Vendor, error) {
	var rows []model.Vendor
	err := s.db.WithContext(ctx).Order("name").Find(&rows).Error
	return rows, err
}

func (s *Store) Overview(ctx context.Context) (Overview, error) {
	db := s.db.WithContext(ctx)
	var data Overview
	if err := db.Order("changed desc").Find(&data.Campaigns).Error; err != nil {
		return data, err
	}
	var err error
	if data.Merchants, err = s.Vendors(ctx); err != nil {
		return data, err
	}
	if err := db.Find(&data.Sources).Error; err != nil {
		return data, err
	}
	var counts []struct {
		SourceID string
		N        int64
	}
	if err := db.Model(&model.Candidate{}).Select("source_id,count(*) as n").Where("processed_hash <> hash").Group("source_id").Scan(&counts).Error; err != nil {
		return data, err
	}
	data.Pending = map[string]int64{}
	for _, r := range counts {
		data.Pending[r.SourceID] = r.N
	}
	err = db.Order("id desc").Limit(30).Find(&data.Audit).Error
	return data, err
}

func (s *Store) Manage(ctx context.Context, actor int64, r request.Manage) error {
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		target := r.Key
		var result *gorm.DB
		switch r.Action {
		case "source", "collect":
			state := model.SourceProgress{SourceID: r.Key}
			if err := tx.Where("source_id = ?", r.Key).FirstOrCreate(&state).Error; err != nil {
				return err
			}
			if r.Action == "collect" && state.Disabled {
				return errors.New("source disabled")
			}
			result = tx.Model(&state).Updates(map[string]any{"next_poll": time.Time{}, "disabled": r.Disabled})
		case "register":
			result = tx.Create(&model.Vendor{ID: r.Key, Name: r.Merchant, Host: r.Host, Manual: true})
		case "promote":
			result = tx.Model(&model.Vendor{}).Where("id = ?", r.Key).Update("manual", true)
		case "vendor":
			result = tx.Model(&model.Vendor{}).Where("id = ?", r.Key).Update("disabled", r.Disabled)
			if result.Error == nil && result.RowsAffected > 0 {
				if err := tx.Model(&model.Campaign{}).Where("merchant_id = ?", r.Key).Update("revision", gorm.Expr("revision + 1")).Error; err != nil {
					return err
				}
			}
		case "create":
			var v model.Vendor
			if err := tx.Where("id = ?", r.Key).Take(&v).Error; err != nil {
				return err
			}
			if v.Disabled {
				return errors.New("vendor disabled")
			}
			key := fmt.Sprintf("manual:%d", now.UnixNano())
			o := model.Offer{Key: key, PlanKey: key, MerchantID: v.ID, Merchant: v.Name, Terms: model.OfferTerms{Plan: r.Title, Coupon: r.Coupon, Conditions: r.Conditions, PurchaseURL: r.URL}, ChangedAt: now, OffersSeenAt: now, Availability: "unknown", EvidenceRank: 4}
			if err := s.saveOffer(tx, model.OfferWithEvidence{CampaignKey: key, Title: r.Title, Record: o, Evidence: model.SourceEvidence{Key: key, Kind: "manual", Name: v.Name, URL: r.URL, SeenAt: now, Quote: r.Conditions}}); err != nil {
				return err
			}
			target = key
		default:
			if r.ID == 0 {
				return gorm.ErrRecordNotFound
			}
			var c model.Campaign
			if err := tx.First(&c, r.ID).Error; err != nil {
				return err
			}
			target = strconv.FormatUint(uint64(r.ID), 10)
			switch r.Action {
			case "remove":
				c.State = model.Removed
				c.TrackStock = false
				c.Reason = "人工下架"
			case "restore":
				if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
					return errors.New("expired")
				}
				c.State = model.Active
				c.Confirmed = now
				c.Changed = now
				c.NextCheck = now
				c.Reason = "人工恢复"
				c.Verified = nil
				c.Method = ""
				if err := refreshStock(tx, &c); err != nil {
					return err
				}
			case "check":
				if c.Terminal() {
					return errors.New("tracking stopped")
				}
				c.NextCheck = now
			case "edit":
				c.Title = r.Title
				c.Changed = now
				if r.Conditions != "" {
					if err := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID).Update("conditions", r.Conditions).Error; err != nil {
						return err
					}
				}
			default:
				return errors.New("invalid operation")
			}
			c.Revision++
			result = tx.Save(&c)
		}
		if result != nil {
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
		}
		if r.Action == "remove" {
			if err := cleanup(tx); err != nil {
				return err
			}
		}
		r.URL = ""
		detail, _ := json.Marshal(r)
		return tx.Create(&model.Audit{Actor: actor, Action: r.Action, Target: target, Detail: string(detail)}).Error
	})
}
