package client

type Patch interface{}

type MergeFromOption interface{}

type MergeFromWithOptimisticLock struct{}

func MergeFrom(obj any) Patch { return nil }

func MergeFromWithOptions(obj any, opts ...MergeFromOption) Patch { return nil }

func StrategicMergeFrom(obj any, opts ...MergeFromOption) Patch { return nil }

type Client interface {
	Patch(obj any, patch Patch) error
}
