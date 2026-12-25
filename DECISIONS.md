# Decisions

Rules the code follows, with the reason for each. Change a rule here in the
same PR that changes the code.

## Undefined results

- An operation with no real answer is an error, never a NaN and never a
  panic: a negative base with a non-integer exponent is
  `result is not a real number`; zero to a negative power and `x/0` are
  `division by zero`.
- The DNS handler is wrapped so that any panic that still slips through is
  logged and answered with SERVFAIL instead of killing the process.

Why: `math/big` panics on undefined operations and miekg/dns does not recover
handler panics, so one query could take the server down (#9).

## Value range

- Every value, intermediate or final, must satisfy
  2^-1048576 <= |v| < 2^1048576 (`maxMagnitudeBits`), or be zero. Outside
  that it is `result too large` / `result too small`, checked as soon as an
  operation produces the value.
- A power is estimated (`exp·log2|base|`) before it is computed, and a result
  far outside the range is rejected without computing it. For a base near 1
  the estimate uses |base|-1, since float64 cannot tell such a base from 1.
  Bases 0 and ±1 are answered directly for any exponent.
- The range is deliberately wider than the output cap (60000 characters), so
  intermediates such as `2^1000000/2^999990` still work.

Why: without a bound a single query could compute millions of digits or
allocate hundreds of MB before any other limit applied (#13). The bound keeps
every operation and every format cheap.

## Integer powers

- Computed by repeated squaring with one guard bit per squaring on top of the
  1024 + 64, and rounded to 1024 bits once, at the end.

Why: each squaring doubles the relative error so far. At exactly 1024 bits
`(1+2^-1000)^(2^1000)` had 154 correct digits.

## Non-integer powers

- `base^exp` with a non-integer `exp` is `e^(exp·ln base)`, computed with
  `ln`/`exp` over `*big.Float` at 1024 + 64 guard bits and rounded to 1024.
  There is no float64 path.

Why: float64 gave 17 correct digits, overflowed for large bases and silently
returned 0 for small ones (#15).

## Output digits

- Integers print in full (up to the output cap). One past 2^1024 that has
  been rounded, and is within the last 10 bits of a 300-digit number followed
  by zeros, prints as that number: `10^600` is 1 and 600 zeros, not a run of
  nines.
- Everything else prints 300 significant digits, trailing zeros trimmed. A
  1024-bit mantissa holds ~308 digits; dropping the last few hides last-bit
  rounding noise, so `8^(1/3)` is `2` and `0.1+0.2` is `0.3`.
- Numbers below 2^-1100 are formatted by scaling with a power of ten, because
  `big.Float`'s exact conversion costs roughly the square of the exponent.

## Tetration

- Operator token is the ASCII word `tet` (case-insensitive like the other
  aliases). Right-associative. Binds tighter than `^`.
- Height (right operand) must be a non-negative integer, else an error.
- Computed by iterated power: x = 1, then repeat `height` times: x = a ^ x,
  using `powBig`. Every step is therefore subject to the value range: a step
  whose result would leave it is rejected before it is computed. There is no
  separate size threshold.
- A tower may stop early, for any height:
  - **Fixed point:** a step that leaves x unchanged means every later step
    does too, so the answer is x (`1 tet (10^300)` = 1,
    `(2^0.5) tet (10^300)` = 2).
  - **2-cycle:** a step that returns x to its value two steps earlier means
    the tower alternates between two values; the parity of the remaining
    height picks one (`0 tet n` alternates 1, 0, 1, ...; bases below
    e^-e ≈ 0.066 settle into a genuine 2-cycle).
    A height past 2^1024 has been rounded, so its parity is not known: a
    tower that alternates is then
    `tetration height too large to tell odd from even`.
- At most 10000 steps (`maxTetSteps`, about a quarter second) for all the
  towers in one expression together. Going over is
  `tetration needs more than 10000 steps`. A single tower gets there only
  with a base close to e^(1/e) ≈ 1.4447 or e^-e ≈ 0.066 (e.g. 1.444, or 0.06
  to 0.09).

Why: the original rule ("if result > 200000 return too large, base-
independent; never analyze feasibility") only stopped towers that grew. Every
base between e^-e and e^(1/e), plus 0 and -1, stays bounded, so
`1 tet 99999999` or `0.5 tet (10^300)` looped for minutes or forever (#17).
Settled towers now return in milliseconds with the right value. The step limit
is per expression because 16 towers fit in one query, and a limit per tower let
that query take seconds.

## Dots

- The labels before the zone are joined with `.`. Between two digits it is a
  decimal point; next to a letter it separates two tokens, so
  `(2.plus.3).times.4` works; anywhere else it is an error.

## DNS answers

- The zone matches case-insensitively (the `-zone` flag too); the answer
  echoes the query name in the case it was asked. Why: resolvers using 0x20
  randomize case and check the reply matches it (#21).
- The expression is the name before the zone with presentation escapes
  undone (`\(` → `(`, `\DDD` → that byte), so parentheses and spaces work in
  names (#23).
- A name is under the zone label by label, not as text: `2+3\.calc.test` is
  the labels `2+3.calc` and `test`, so it is outside `calc.test`. Classes
  other than IN are REFUSED too.
- A result longer than 255 bytes is split into consecutive strings of one
  TXT record. Over UDP the reply is sized to the client's buffer (512, or
  its EDNS0 size, but at most 1232 bytes); an answer that does not fit is
  dropped with TC set so the client retries over TCP (#19). Why 1232: larger
  datagrams get fragmented or, on macOS, not sent at all, and the source of a
  UDP query can be forged, so a large reply could be aimed at someone else.
- A TCP client gets 30 seconds to accept each answer and is then
  disconnected, so one that never reads cannot hold its connection open.
- The log shows the first 80 characters of a result and its length. Why: a
  36-byte query could otherwise add 60 KB to the log.
- ANY is answered like TXT. Why: NODATA for ANY tells a resolver that the
  name has no records of any type, and it may cache that for TXT as well.
- EDNS0: a query with an OPT record gets one back with the DO bit copied; a
  version other than 0 is BADVERS.
- The server does not start with a `-zone` it cannot serve (the root, a
  malformed name, or one longer than 243 characters).
- NODATA answers carry the zone SOA in the authority section, minimum TTL
  60, so resolvers can cache them; an SOA query at the apex is answered
  (#25).
- TTLs: 3600 for a value, 60 for an error, so a fix is not hidden for long.
