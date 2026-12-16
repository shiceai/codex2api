package convert

import "slices"

// SupportedEffort 把推理强度换成模型支持的档位：order 是这个入站认得的档位（从低到高），supported 是模型支持的
// （从低到高，见 upstream.Model.Efforts）。支持、不知道（supported 为空、effort 不在 order 里）时原样返回；不支持时
// 在 order 里往下取最近的一档，没有更低的再往上取，都不支持时原样返回。只在 order 的档位里取，不会换成 ultra 这类特殊档位。
func SupportedEffort(effort string, order, supported []string) string {
	i := slices.Index(order, effort)
	if i < 0 || len(supported) == 0 || slices.Contains(supported, effort) {
		return effort
	}
	for j := i - 1; j >= 0; j-- {
		if slices.Contains(supported, order[j]) {
			return order[j]
		}
	}
	for j := i + 1; j < len(order); j++ {
		if slices.Contains(supported, order[j]) {
			return order[j]
		}
	}
	return effort
}
