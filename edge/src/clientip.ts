/**
 * Returns the rate-limit subject for a client address: IPv4 as is, IPv6 as
 * its /64. A subscriber usually holds a whole /64, so keying on the full
 * address would hand one client 2^64 buckets. Matches ipHash in
 * backend/handlers/assistant.go and httprate's /64 bucketing.
 */
export function rateLimitSubject(ip: string): string {
  if (!ip.includes(":")) return ip;
  const hextets = parseIPv6(ip);
  if (!hextets) return ip;

  // IPv4-mapped addresses count as IPv4, as Go's To4 treats them.
  if (hextets.slice(0, 5).every((part) => part === 0) && hextets[5] === 0xffff) {
    const [high = 0, low = 0] = hextets.slice(6);
    return `${high >> 8}.${high & 255}.${low >> 8}.${low & 255}`;
  }
  return `${hextets
    .slice(0, 4)
    .map((part) => part.toString(16))
    .join(":")}::/64`;
}

/** Expands an IPv6 address, including :: and a dotted IPv4 tail, to eight 16-bit groups. */
function parseIPv6(address: string): number[] | null {
  const halves = address.split("%")[0]?.split("::") ?? [];
  if (halves.length > 2) return null;

  const groups = (half: string | undefined): number[] | null => {
    if (!half) return [];
    const parsed: number[] = [];
    const parts = half.split(":");
    for (const [index, part] of parts.entries()) {
      if (index === parts.length - 1 && part.includes(".")) {
        const octets = part.split(".").map(Number);
        if (octets.length !== 4 || octets.some((octet) => !Number.isInteger(octet) || octet < 0 || octet > 255)) {
          return null;
        }
        const [a = 0, b = 0, c = 0, d = 0] = octets;
        parsed.push((a << 8) | b, (c << 8) | d);
      } else if (/^[0-9a-f]{1,4}$/i.test(part)) {
        parsed.push(parseInt(part, 16));
      } else {
        return null;
      }
    }
    return parsed;
  };

  const head = groups(halves[0]);
  const tail = groups(halves[1]);
  if (!head || !tail) return null;
  if (halves.length === 1) return head.length === 8 ? head : null;
  const missing = 8 - head.length - tail.length;
  return missing >= 1 ? [...head, ...new Array<number>(missing).fill(0), ...tail] : null;
}

/**
 * The address with its host part dropped before hashing: IPv4 to its /24,
 * IPv6 to its /48. Returns "" for anything unparseable.
 */
export function truncatedAddress(ip: string): string {
  if (!ip.includes(":")) {
    const octets = ip.split(".");
    const valid = octets.length === 4 && octets.every((octet) => /^\d{1,3}$/.test(octet) && Number(octet) <= 255);
    return valid ? `${octets.slice(0, 3).join(".")}.0/24` : "";
  }
  const subject = rateLimitSubject(ip);
  if (!subject.endsWith("::/64")) return subject.includes(":") ? "" : truncatedAddress(subject);
  return `${subject.split(":").slice(0, 3).join(":")}::/48`;
}
