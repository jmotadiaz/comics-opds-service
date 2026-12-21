package archive

// NaturalLess compares two strings using case-insensitive natural ordering
// so "Page 2.jpg" sorts before "Page 10.jpg" and "01.jpg" before "02.jpg".
func NaturalLess(a, b string) bool {
	ia, ib := 0, 0
	na, nb := len(a), len(b)

	for ia < na && ib < nb {
		ca, cb := a[ia], b[ib]
		aDigit := ca >= '0' && ca <= '9'
		bDigit := cb >= '0' && cb <= '9'

		if aDigit && bDigit {
			// Skip leading zeros while tracking count for deterministic tie-breaking.
			za := ia
			for ia < na && a[ia] == '0' {
				ia++
			}
			zb := ib
			for ib < nb && b[ib] == '0' {
				ib++
			}

			// Find end of digit runs.
			ea := ia
			for ea < na && a[ea] >= '0' && a[ea] <= '9' {
				ea++
			}
			eb := ib
			for eb < nb && b[eb] >= '0' && b[eb] <= '9' {
				eb++
			}

			lenA := ea - ia
			lenB := eb - ib
			if lenA != lenB {
				return lenA < lenB
			}
			for k := 0; k < lenA; k++ {
				if a[ia+k] != b[ib+k] {
					return a[ia+k] < b[ib+k]
				}
			}
			// Numerically equal; shorter leading-zero prefix comes first.
			if (ia - za) != (ib - zb) {
				return (ia - za) < (ib - zb)
			}
			ia = ea
			ib = eb
			continue
		}

		la := toLowerASCII(ca)
		lb := toLowerASCII(cb)
		if la != lb {
			return la < lb
		}
		ia++
		ib++
	}

	if na != nb {
		return na < nb
	}
	return a < b
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
