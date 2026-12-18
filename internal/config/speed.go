package config

type Speed string

const (
	SpeedAuto     Speed = "auto"
	SpeedStandard Speed = "standard"
	SpeedFast     Speed = "fast"
	SpeedFlex     Speed = "flex"
)

func (s Speed) Valid() bool {
	switch s {
	case "", SpeedAuto, SpeedStandard, SpeedFast, SpeedFlex:
		return true
	}
	return false
}
