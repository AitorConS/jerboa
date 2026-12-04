/* Modified by the Jerboa contributors; see NOTICE. */
/* Various now() callbacks that can be accessed from both the kernel and from
 * the userspace vdso
 *
 * Currently we only support callbacks for pvclock, but others could be
 * implemented by following the general model used here for pvclock
 *
 * NOTE: All functions that can be accessed from the VDSO must be prepended
 * with VDSO or marked static
 */

#include <kernel.h>
#include <pvclock.h>

#ifndef BUILD_VDSO
VVAR_DEF(struct vdso_dat_struct, vdso_dat) = {
    .rtc_offset = 0,
    .pvclock_offset = 0,
    .clock_src = VDSO_CLOCK_SYSCALL
};
#endif

#define __vdso_dat (&(VVAR_REF(vdso_dat)))
extern VVAR void * pvclock_page;
#define __vdso_pvclock ((volatile struct pvclock_vcpu_time_info *)(((unsigned long)&pvclock_page) \
                                                                   + __vdso_dat->pvclock_offset))

VDSO u64
vdso_pvclock_now_ns(volatile struct pvclock_vcpu_time_info * vclock)
{
    u32 version;
    u64 result;

    do {
        /* mask update-in-progress so we don't match */
        version = vclock->version & ~1;
#ifdef __x86_64__
        /* The pvclock page is cached shared memory: x86 load ordering plus
         * a compiler barrier protects its versioned fields. Serialize the
         * counter itself with RDTSCP or LFENCE/RDTSC as appropriate. */
        smp_read_barrier();
        u64 delta = rdtsc_ordered() - vclock->tsc_timestamp;
#else
        read_barrier();
        u64 delta = rdtsc() - vclock->tsc_timestamp;
#endif
        if (vclock->tsc_shift < 0) {
            delta >>= -vclock->tsc_shift;
        } else {
            delta <<= vclock->tsc_shift;
        }
        /* when moving to SMP: if monotonicity flag is unset, we will
           have to check for last reading and insure that time doesn't
           regress */
        result = vclock->system_time +
            (((u128)delta * vclock->tsc_to_system_mul) >> 32);
#ifdef __x86_64__
        smp_read_barrier();
#else
        read_barrier();
#endif
    } while (version != vclock->version);
    return result;
}

static inline timestamp
vdso_now_pvclock(void)
{
    return nanoseconds(vdso_pvclock_now_ns(__vdso_pvclock));
}

static inline timestamp
vdso_now_none(void)
{
    return VDSO_NO_NOW;
}

#ifdef __aarch64__
static inline timestamp vdso_now_arm_counter(void)
{
    u64 count;
    /* Order the counter read after prior memory accesses, on all ARMv8 CPUs. */
    asm volatile("isb; mrs %0, CNTVCT_EL0" : "=r"(count) :: "memory");
    u64 frequency = __vdso_dat->machine.counter_frequency;
    if (!frequency)
        return VDSO_NO_NOW;
    u64 secs = count / frequency;
    u64 fraction = count - secs * frequency;
    return seconds(secs) | ((fraction << 32) / frequency);
}
#endif

typedef timestamp (*vdso_now_fn)(void);

static inline vdso_now_fn
vdso_get_now_fn(vdso_clock_id id)
{
    switch (id) {
#ifdef __aarch64__
    case VDSO_CLOCK_ARM_COUNTER:
        return vdso_now_arm_counter;
#endif
    case VDSO_CLOCK_PVCLOCK:
        return vdso_now_pvclock;
    default:
        return vdso_now_none;
    }
}

/* don't want to mess with closures in the VDSO ... */
VDSO timestamp
vdso_now(clock_id id)
{
    timestamp _now = VDSO_NO_NOW, _off = 0, _ival = 0;
    u64 _gen;

    do {
        _gen = __vdso_dat->vdso_gen & ~1ull;
        switch (id) {
        case CLOCK_ID_MONOTONIC:
        case CLOCK_ID_MONOTONIC_RAW:
        case CLOCK_ID_MONOTONIC_COARSE:
        case CLOCK_ID_BOOTTIME:
            _now = vdso_get_now_fn(__vdso_dat->clock_src)();
            if (id == CLOCK_ID_MONOTONIC_RAW)
                break;
            _off = clock_freq_adjust(_now - __vdso_dat->last_raw);
            break;

        case CLOCK_ID_REALTIME:
        case CLOCK_ID_REALTIME_COARSE:
            _now = vdso_get_now_fn(__vdso_dat->clock_src)();
            _off = __vdso_dat->rtc_offset;
            _ival = _now - __vdso_dat->last_raw;
            _off += clock_freq_adjust(_ival);
            _off += clock_phase_adjust(_now, _ival);
            break;

        default:
            break;
        }
        smp_read_barrier();
    } while (__vdso_dat->vdso_gen != _gen);

    if (_now == VDSO_NO_NOW)
        return VDSO_NO_NOW;

    return _now + _off;
}

#ifdef __x86_64__
VDSO int
vdso_getcpu(unsigned *cpu, unsigned *node)
{
    if (__vdso_dat->machine.platform_has_rdtscp) {
        if (cpu)
            asm volatile("rdtscp" : "=c" (*cpu) :: "eax", "edx");
        if (node)
            *node = 0;
        return 0;
    }
    return -1;
}
#endif
