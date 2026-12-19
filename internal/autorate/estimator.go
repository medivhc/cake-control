package autorate

// EWMA 复刻 Linux sch_cake.c 的 cake_ewma()：
//
//	avg - avg>>shift + sample>>shift
//
// shift=2 约等于 alpha=1/4，shift=8 约等于 alpha=1/256。
// 见 docs/DESIGN.md §7.2；W-12 用固定 trace 做内核等价 golden。
func EWMA(avg, sample uint64, shift uint) uint64 {
	if shift >= 64 {
		return avg
	}
	return avg - (avg >> shift) + (sample >> shift)
}

// PeakCeiling 返回 15/16 峰值上界，并与 max 取小。
// 见 docs/DESIGN.md §7.3、§7.4。
func PeakCeiling(maxBps, peakBps uint64) uint64 {
	if peakBps == 0 {
		return maxBps
	}
	// floor(peak * 15 / 16)，拆成商和余数避免乘法溢出。
	ceiling := peakBps/16*15 + (peakBps%16)*15/16
	if ceiling == 0 {
		ceiling = peakBps
	}
	if maxBps != 0 && ceiling > maxBps {
		return maxBps
	}
	return ceiling
}
