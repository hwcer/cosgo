package zset

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/hwcer/cosgo/utils"
)

// Number 支持所有可排序的数值类型及其自定义类型。
type Number interface {
	utils.Integer | ~float32 | ~float64
}

// Option 配置集合的排序、容量和存储。
type Option func(*options)

type options struct {
	order       int8
	orderSet    bool
	maxSize     int32
	reserveSize int32
	storage     any
	full        bool
}

// WithOrder 负数降序，正数升序。未指定时沿用存储方向，存储未指定时默认降序。
func WithOrder(order int8) Option {
	return func(o *options) {
		o.order = order
		o.orderSet = true
	}
}

// WithMaxSize 限制可见成员数，0 表示不限制。
func WithMaxSize(size int32) Option {
	return func(o *options) { o.maxSize = size }
}

// WithReserveSize 设置隐藏的候补人数，默认 10，0 关闭。未限制人数时忽略。
func WithReserveSize(size int32) Option {
	return func(o *options) { o.reserveSize = size }
}

// WithStorage 启用启动加载和同步写入，分数类型须与 New 一致。
func WithStorage[T Number](storage Storage[T]) Option {
	if storage == nil || (reflect.ValueOf(storage).Kind() == reflect.Ptr && reflect.ValueOf(storage).IsNil()) {
		return nil
	}
	return func(o *options) { o.storage = storage }
}

// WithFullStorage 全量保存，守门员和懒淘汰只限制内存。默认关闭。
func WithFullStorage() Option {
	return func(o *options) { o.full = true }
}

// New 创建有序集合，持久化模式在完整恢复数据后才返回实例。
func New[T Number](opts ...Option) (*ZSet[T], error) {
	o := options{order: -1, reserveSize: 10}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("zset: nil option")
		}
		opt(&o)
	}
	// 带排序方向的存储可作为默认值，避免在两个构造函数里重复配置。
	if ordered, ok := o.storage.(interface{ Order() int8 }); ok {
		order := ordered.Order()
		if o.orderSet && (o.order == 0 || (o.order < 0) != (order < 0)) {
			return nil, errors.New("zset: order conflicts with storage order")
		}
		o.order = order
	}
	if o.order == 0 || o.maxSize < 0 || o.reserveSize < 0 {
		return nil, errors.New("zset: order must be nonzero and sizes must be nonnegative")
	}
	if o.full && o.storage == nil {
		return nil, errors.New("zset: full storage requires WithStorage")
	}
	z := &ZSet[T]{dict: make(map[string]*zNode[T]), zsl: zslCreate[T](o.order), maxSize: int64(o.maxSize)}
	kind := reflect.TypeOf(T(0)).Kind()
	z.floating = kind == reflect.Float32 || kind == reflect.Float64
	if z.maxSize > 0 {
		z.capacity = z.maxSize + int64(o.reserveSize)
	}
	if o.storage != nil {
		storage, ok := o.storage.(Storage[T])
		if !ok {
			return nil, fmt.Errorf("zset: storage %T incompatible with score type %T", o.storage, T(0))
		}
		z.storage = storage
		if z.capacity > 0 && !o.full {
			z.batch, ok = storage.(AtomicStorage[T])
			if !ok {
				return nil, ErrAtomicStorageRequired
			}
		}
		z.full = o.full
		if err := storage.Load(z.capacity, o.order, z.restore); err != nil {
			return nil, fmt.Errorf("zset: load: %w", err)
		}
		z.updateGuard()
	}
	return z, nil
}
