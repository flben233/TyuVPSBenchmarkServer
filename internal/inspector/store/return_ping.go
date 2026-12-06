package store

import (
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/response"
	"context"
	"fmt"
	"strconv"
	"time"
)

const returnPingMeasurement = "return_ping"

func SaveReturnPing(req request.PutReturnPingRequest) error {
	ctx := context.Background()
	sender := senderPool.Get()
	defer senderPool.Put(sender)
	for _, sample := range req.Samples {
		err := sender.Table(returnPingMeasurement).
			Symbol("host_id", strconv.FormatInt(req.HostID, 10)).
			Symbol("isp", sample.ISP).
			Symbol("target", sample.Target).
			Int64Column("sent", sample.Sent).
			Int64Column("received", sample.Received).
			Float64Column("rtt_total", sample.RTT*float64(sample.Received)).
			At(ctx, req.Time)
		if err != nil {
			return err
		}
	}
	return sender.Flush(ctx)
}

func QueryReturnPing(hostID, start, end int64, interval string) ([]response.ReturnPingPoint, error) {
	if !validIntervalRegex.MatchString(interval) {
		return nil, fmt.Errorf("invalid interval format: %s", interval)
	}
	query := fmt.Sprintf(`SELECT ts, isp, target, SUM(sent), SUM(received), SUM(rtt_total)
		FROM %s WHERE host_id = $1 AND ts >= $2 AND ts <= $3
		SAMPLE BY %s ALIGN TO CALENDAR ORDER BY ts ASC, isp ASC, target ASC LIMIT %d`,
		returnPingMeasurement, interval, PointsLimit*3)
	rows, err := pgConn.Query(context.Background(), query, strconv.FormatInt(hostID, 10), time.Unix(0, start).UTC(), time.Unix(0, end).UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	points := make([]response.ReturnPingPoint, 0)
	for rows.Next() {
		var point response.ReturnPingPoint
		var total float64
		if err := rows.Scan(&point.Time, &point.ISP, &point.Target, &point.Sent, &point.Received, &total); err != nil {
			return nil, err
		}
		if point.Received > 0 {
			rtt := total / float64(point.Received)
			point.RTT = &rtt
		}
		points = append(points, point)
	}
	return points, rows.Err()
}
