package config

type Speed string

const (
	SpeedAuto      Speed = "auto"
	SpeedStandard  Speed = "standard"
	SpeedFast      Speed = "fast"
	SpeedUltrafast Speed = "ultrafast"
	SpeedFlex      Speed = "flex"
)

func (s Speed) Valid() bool {
	switch s {
	case "", SpeedAuto, SpeedStandard, SpeedFast, SpeedUltrafast, SpeedFlex:
		return true
	}
	return false
}
