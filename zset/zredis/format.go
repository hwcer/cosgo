package zredis

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-redis/redis/v8"
)

// ErrStorageFormat 表示数据缺少格式标记或当前实例的分数编码与存储不兼容。
var ErrStorageFormat = errors.New("zredis: incompatible or unmarked storage format")

// checkFormat 校验分数类型、方向和同分编码。读取空榜不写库，首次写入才声明格式。
// 一个键只允许单个实例负责写入。声明成功后，实例生命周期内沿用该格式。
func (this *Storage[T]) checkFormat(create bool) error {
	if this.verified.Load() {
		return nil
	}
	if this.client == nil || this.key == "" || this.order == 0 {
		return errors.New("zredis: invalid client, key or order")
	}
	ctx := context.Background()
	key := this.key + ":zredis:format"
	format, err := this.client.Get(ctx, key).Result()
	if err != nil && err != redis.Nil {
		return err
	}
	if err == redis.Nil {
		count, readErr := this.client.ZCard(ctx, this.key).Result()
		if readErr != nil {
			return readErr
		}
		if count != 0 {
			return fmt.Errorf("%w: %q already contains scores without a format marker", ErrStorageFormat, this.key)
		}
		if !create {
			return nil
		}
		ok, err := this.client.SetNX(ctx, key, this.format, 0).Result()
		if err != nil {
			return err
		}
		if ok {
			this.verified.Store(true)
			return nil
		}
		format, err = this.client.Get(ctx, key).Result()
		if err != nil {
			return err
		}
	}
	if format != this.format {
		return fmt.Errorf("%w: %q has %q, expected %q", ErrStorageFormat, this.key, format, this.format)
	}
	this.verified.Store(true)
	return nil
}
