package vpninterface

import (
	"errors"
	"fmt"
)

// Parameters is the supported AWG1 wire format. Unknown generations must be rejected on import.
type Parameters struct {
	JC   int `json:"jc"`
	JMin int `json:"jmin"`
	JMax int `json:"jmax"`
	S1   int `json:"s1"`
	S2   int `json:"s2"`
}

func DefaultParameters() *Parameters { return &Parameters{5, 50, 1000, 134, 90} }
func (p Parameters) Validate() error {
	if p.JC < 0 || p.JC > 128 || p.JMin < 0 || p.JMax < p.JMin || p.JMax > 65507 || p.S1 < 0 || p.S1 > 1024 || p.S2 < 0 || p.S2 > 1024 {
		return errors.New("AWG1 parameter out of range")
	}
	return nil
}
func (p Parameters) IPC(h [4]uint32) string {
	return fmt.Sprintf("jc=%d\njmin=%d\njmax=%d\ns1=%d\ns2=%d\nh1=%d\nh2=%d\nh3=%d\nh4=%d\n", p.JC, p.JMin, p.JMax, p.S1, p.S2, h[0], h[1], h[2], h[3])
}
func (p Parameters) Client(h [4]uint32) string {
	return fmt.Sprintf("Jc = %d\nJmin = %d\nJmax = %d\nS1 = %d\nS2 = %d\nH1 = %d\nH2 = %d\nH3 = %d\nH4 = %d\n", p.JC, p.JMin, p.JMax, p.S1, p.S2, h[0], h[1], h[2], h[3])
}
