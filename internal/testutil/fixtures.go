package testutil

import (
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
)

// NewVirtualClock 返回 Unix epoch 起步的虚拟时钟。
func NewVirtualClock() *clock.VirtualClock { return clock.NewVirtual(time.Unix(0, 0).UTC()) }

// Document 返回一份 W-10 可用的最小策略文档 fixture。
func Document() apiv1.Document {
	return apiv1.Document{
		APIVersion: apiv1.APIVersion,
		ID:         "fixture",
		Name:       "fixture",
		Links: []apiv1.LinkPolicy{{
			Link:      "wan0",
			Direction: apiv1.DirIngress,
			Rate: apiv1.RatePolicy{
				MinBps: 1_000_000, MaxBps: 100_000_000, InitialBps: 20_000_000,
				Autorate: "hybrid", TargetMS: 5, IntervalMS: 100, PeakHold: true,
			},
			Shaper: apiv1.ShaperPolicy{TinMode: "diffserv4", FlowMode: "triple"},
		}},
		Defaults: apiv1.Defaults{Class: "best_effort"},
	}
}

// Sample 返回一个 autorate 合成样本。
func Sample(link string) autorate.Sample {
	return autorate.Sample{
		Link:           link,
		At:             time.Unix(0, 0).UTC(),
		CurrentRateBps: 20_000_000,
		BaseDelay:      20 * time.Millisecond,
		PeakDelay:      21 * time.Millisecond,
		AvgDelay:       20 * time.Millisecond,
		Packets:        1000,
	}
}
