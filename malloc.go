package main

// #include <malloc.h>
import "C"

import "log"

// returnImageMemory makes glibc give every large block back to the system as soon
// as it is freed. Call it once, before any image is loaded.
//
// 🔴 Without it pageBudget bounds the pages and not the process. Out of the box
// glibc raises its mmap threshold the first time a big block is freed, and from
// then on carves pixel buffers out of per-thread heaps, where one small live
// allocation pins everything below it. Pages are made on whatever thread is
// free, so those heaps multiply. Measured in a 4K two-up slideshow, resident
// memory passed 500 MB and was still growing, on a Pi with about 545 MB to spare.
// Setting the threshold by hand also switches the automatic raising off.
//
// 1 MiB is far below any picture and far above the small allocations that would
// be slowed down by a system call each.
func returnImageMemory() {
	if C.mallopt(C.M_MMAP_THRESHOLD, 1<<20) == 0 {
		log.Print("Unable to set the malloc threshold: freed images may stay resident")
	}
}
