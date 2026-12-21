package main

import (
	"context"
	"time"
)

// SampleQuery is a range of stored samples, from Since up to the newest record.
// A zero Since means from the beginning.
type SampleQuery struct {
	Since time.Time
}

// SampleSource reads back stored samples, oldest first. The history handlers
// take one of these rather than a path, so where the samples live is not
// theirs to know.
//
// ctx is unused by the log-file reader but part of the contract: a query that
// outlives the request that asked for it should be abandoned, not finished.
type SampleSource[T Timestamped] interface {
	Samples(ctx context.Context, query SampleQuery) ([]T, error)
}

// LogFileSource reads samples out of a JSON Lines log.
type LogFileSource[T Timestamped] struct {
	path string
}

func NewLogFileSource[T Timestamped](path string) LogFileSource[T] {
	return LogFileSource[T]{path: path}
}

func (source LogFileSource[T]) Samples(_ context.Context, query SampleQuery) ([]T, error) {
	return LoadSamplesSince[T](source.path, query.Since)
}
