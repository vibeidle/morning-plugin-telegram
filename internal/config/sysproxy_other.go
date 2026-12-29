//go:build !darwin && !windows

package config

func readOSProxy() SystemProxy {
	return SystemProxy{}
}
