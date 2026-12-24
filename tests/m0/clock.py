#!/usr/bin/env python3
"""Ubuntu's clock runs at the right speed and is never set back. Part of M0-01.

Compares the monotonic clock, which every timeout uses, with a time server over 45 seconds,
and notes every moment at which the time of day moves against the monotonic clock.

On 22 December 2026 the clock ran 8.33% too fast and was set back twice a minute, until
Ubuntu's own time service was turned off. setup.sh does that now, and `make doctor` checks it.
"""
import socket
import struct
import time

from lib import check, main, run

SERVER, YEAR_1970 = "ntp.ubuntu.com", 2208988800         # time servers count from 1900


def server_time():
    """The server's time, the monotonic time halfway through the question, and how long it took."""
    best = None
    for _ in range(6):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as link:
            link.settimeout(2)
            asked = time.monotonic()
            link.sendto(b"\x1b" + bytes(47), (SERVER, 123))
            try:
                seconds, fraction = struct.unpack("!II", link.recv(48)[40:48])
            except TimeoutError:
                continue                     # UDP answers can get lost
            took = time.monotonic() - asked
        if best is None or took < best[2]:
            best = (seconds - YEAR_1970 + fraction / 2 ** 32, asked + took / 2, took)
    assert best, f"{SERVER} does not answer"
    return best


@check("the clock runs at the right speed and is never set back")
def _():
    begin, offset, jumps = server_time(), time.time() - time.monotonic(), []
    end = time.monotonic() + 45
    while time.monotonic() < end:
        time.sleep(0.05)
        now = time.time() - time.monotonic()
        if abs(now - offset) > 0.02:
            jumps.append(now - offset)
            print(f"      after {45 - (end - time.monotonic()):4.1f} s the time of day moved by {jumps[-1]:+.3f} s", flush=True)
        offset = now
    last = server_time()
    passed, counted = last[0] - begin[0], last[1] - begin[1]
    speed, doubt = 100 * (counted / passed - 1), 100 * (begin[2] + last[2]) / 2 / passed
    source = open("/sys/devices/system/clocksource/clocksource0/current_clocksource").read().strip()
    service = run("systemctl", "is-active", "systemd-timesyncd", ok=False).stdout.strip()
    print(f"      clock source {source}, Ubuntu's time service is {service}, and the time of day is {last[1] + offset - last[0]:+.2f} s off")
    said = f"{counted:.2f} s counted while {passed:.2f} s passed: {speed:+.2f}% (at most {doubt:.2f} points off), {len(jumps)} jumps"
    assert abs(speed) < 1 and min(jumps, default=0) > -0.1, said
    return said


if __name__ == "__main__":
    main()
