// Package dotenv 读取 .env 文件为键值对，不修改当前进程环境。
package dotenv

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/subosito/gotenv"
)

// Read 依次读取多个 .env 文件，后读的覆盖先读的同名变量；文件不存在时跳过
func Read(paths ...string) (map[string]string, error) {
	env := map[string]string{}
	for _, p := range paths {
		kv, err := gotenv.Read(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read env file %s: %w", p, err)
		}
		for k, v := range kv {
			env[k] = v
		}
	}
	return env, nil
}
