import { describe, expect, it } from "vitest";
import { rateLimitSubject } from "../src/clientip";

describe("rateLimitSubject", () => {
  it.each([
    ["203.0.113.7", "203.0.113.7"],
    ["2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64"],
    ["2001:db8:1:2::9", "2001:db8:1:2::/64"],
    ["2001:DB8:0001:0002:ffff::1", "2001:db8:1:2::/64"],
    ["2001:db8::1", "2001:db8:0:0::/64"],
    ["fe80::1%eth0", "fe80:0:0:0::/64"],
    ["::1", "0:0:0:0::/64"],
    ["::ffff:198.51.100.4", "198.51.100.4"],
    ["::ffff:c633:6404", "198.51.100.4"],
    ["2001:db8:1:2:3:4:203.0.113.7", "2001:db8:1:2::/64"],
  ])("maps %s to %s", (ip, subject) => {
    expect(rateLimitSubject(ip)).toBe(subject);
  });

  it("puts every address in a /64 in one bucket and other /64s in their own", () => {
    const sameNetwork = ["2001:db8:aa:bb::1", "2001:db8:aa:bb:ffff:ffff:ffff:ffff", "2001:db8:aa:bb:1234::"];
    expect(new Set(sameNetwork.map(rateLimitSubject)).size).toBe(1);
    expect(rateLimitSubject("2001:db8:aa:bc::1")).not.toBe(rateLimitSubject(sameNetwork[0] ?? ""));
  });

  it.each(["not-an-ip", "1:2:3", "1::2::3", "2001:db8::zzzz", "::ffff:1.2.3.999"])(
    "leaves the unparseable %s unchanged",
    (value) => {
      expect(rateLimitSubject(value)).toBe(value);
    },
  );
});
