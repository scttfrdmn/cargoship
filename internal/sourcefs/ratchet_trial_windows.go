package sourcefs

// RatchetTrial is a throwaway for the CI trial of #3114: a new function over
// the complexity thresholds, which the ratchet must refuse. It never merges.
func RatchetTrial(n int) int {
	total := 0
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			for j := 0; j < i; j++ {
				if j%3 == 0 {
					if j%5 == 0 {
						total += j
					} else if j%7 == 0 {
						total -= j
					} else {
						total++
					}
				}
			}
		} else if i%11 == 0 {
			for j := 0; j < i; j++ {
				if j%13 == 0 && j%17 != 0 {
					if j%19 == 0 {
						total *= 2
					} else {
						total--
					}
				}
			}
		} else {
			switch {
			case i%23 == 0:
				total += 23
			case i%29 == 0:
				total += 29
			}
		}
	}
	return total
}

// ratchetTrialHidden is a throwaway for the same trial: the ratchet must
// refuse its //nolint, a form the first guard missed.
//
//nolint:errcheck, funlen
func ratchetTrialHidden() int { return RatchetTrial(3) }
