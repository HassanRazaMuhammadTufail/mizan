package consumer

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
)

// Lag measures, from the broker, how far the consumer group is behind on
// each partition of its topics: the partition's end offset (high
// watermark) less the group's committed offset, or less the log start
// offset where the group has committed nothing (a new group reads from the
// start). The inbox commits an offset only after the records below it were
// applied in committed database transactions, so a lag of 0 means
// everything Kafka holds for that partition is in the database. The engine
// uses it to tell a partition that is caught up from one that is merely
// slow (docs/design/aml.md, "Why a watermark").
//
// It reads the group's committed offsets, so it measures every member of
// the group, wherever it runs. Lag implements engine.LagSource.
type Lag struct {
	client *kgo.Client
	group  string
	topics []string
}

// NewLag returns a Lag for group over topics, reaching the broker with
// opts (seed brokers and transport; no consumer options). Close it.
func NewLag(group string, topics []string, opts ...kgo.Opt) (*Lag, error) {
	if group == "" || len(topics) == 0 {
		return nil, errors.New("consumer: lag needs a group and at least one topic")
	}
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("consumer: lag client: %w", err)
	}
	return &Lag{client: cl, group: group, topics: append([]string(nil), topics...)}, nil
}

// Close releases the client.
func (l *Lag) Close() { l.client.Close() }

// Lag returns every partition's lag. A partition whose offsets could not
// be read is left out; the engine treats it as behind.
func (l *Lag) Lag(ctx context.Context) (map[engine.Partition]int64, error) {
	parts, err := l.partitions(ctx)
	if err != nil {
		return nil, err
	}
	end, err := l.offsets(ctx, parts, -1)
	if err != nil {
		return nil, err
	}
	start, err := l.offsets(ctx, parts, -2)
	if err != nil {
		return nil, err
	}
	committed, err := l.committed(ctx, parts)
	if err != nil {
		return nil, err
	}
	out := make(map[engine.Partition]int64, len(end))
	for p, e := range end {
		s, ok := start[p]
		if !ok {
			continue
		}
		at := s
		if c, ok := committed[p]; ok && c > at {
			at = c
		}
		out[p] = max(e-at, 0)
	}
	return out, nil
}

// partitions lists each topic's partitions from the broker's metadata.
func (l *Lag) partitions(ctx context.Context) (map[string][]int32, error) {
	req := kmsg.NewPtrMetadataRequest()
	for _, t := range l.topics {
		rt := kmsg.NewMetadataRequestTopic()
		rt.Topic = kmsg.StringPtr(t)
		req.Topics = append(req.Topics, rt)
	}
	resp, err := req.RequestWith(ctx, l.client)
	if err != nil {
		return nil, fmt.Errorf("consumer: lag metadata: %w", err)
	}
	out := map[string][]int32{}
	for _, t := range resp.Topics {
		name := ""
		if t.Topic != nil {
			name = *t.Topic
		}
		if err := kerr.ErrorForCode(t.ErrorCode); err != nil {
			return nil, fmt.Errorf("consumer: lag metadata for %s: %w", name, err)
		}
		for _, p := range t.Partitions {
			out[name] = append(out[name], p.Partition)
		}
		sort.Slice(out[name], func(i, j int) bool { return out[name][i] < out[name][j] })
	}
	return out, nil
}

// offsets lists each partition's latest (-1) or earliest (-2) offset.
func (l *Lag) offsets(ctx context.Context, parts map[string][]int32, at int64) (map[engine.Partition]int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID = -1
	for t, ps := range parts {
		rt := kmsg.NewListOffsetsRequestTopic()
		rt.Topic = t
		for _, p := range ps {
			rp := kmsg.NewListOffsetsRequestTopicPartition()
			rp.Partition, rp.Timestamp, rp.CurrentLeaderEpoch = p, at, -1
			rt.Partitions = append(rt.Partitions, rp)
		}
		req.Topics = append(req.Topics, rt)
	}
	resp, err := req.RequestWith(ctx, l.client)
	if err != nil {
		return nil, fmt.Errorf("consumer: lag offsets: %w", err)
	}
	out := map[engine.Partition]int64{}
	for _, t := range resp.Topics {
		for _, p := range t.Partitions {
			if kerr.ErrorForCode(p.ErrorCode) != nil {
				continue // unknown: the engine holds back for it
			}
			out[engine.Partition{Topic: t.Topic, Partition: p.Partition}] = p.Offset
		}
	}
	return out, nil
}

// committed lists the group's committed offsets; a partition without one
// is left out.
func (l *Lag) committed(ctx context.Context, parts map[string][]int32) (map[engine.Partition]int64, error) {
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Group = l.group
	for t, ps := range parts {
		rt := kmsg.NewOffsetFetchRequestTopic()
		rt.Topic, rt.Partitions = t, ps
		req.Topics = append(req.Topics, rt)
	}
	resp, err := req.RequestWith(ctx, l.client)
	if err != nil {
		return nil, fmt.Errorf("consumer: lag committed offsets: %w", err)
	}
	if err := kerr.ErrorForCode(resp.ErrorCode); err != nil {
		return nil, fmt.Errorf("consumer: lag committed offsets: %w", err)
	}
	out := map[engine.Partition]int64{}
	for _, t := range resp.Topics {
		for _, p := range t.Partitions {
			if kerr.ErrorForCode(p.ErrorCode) != nil || p.Offset < 0 {
				continue
			}
			out[engine.Partition{Topic: t.Topic, Partition: p.Partition}] = p.Offset
		}
	}
	return out, nil
}
