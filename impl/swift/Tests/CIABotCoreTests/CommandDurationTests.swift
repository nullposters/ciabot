import Testing

@testable import CIABotCore

@Test(arguments: [
    ("1s", 1), ("30m", 1_800), ("1h30m", 5_400), ("2d 12h", 216_000),
    ("\n  1D   02H 3m04S\t", 93_784), ("1w", 604_800), ("0h1s", 1),
])
func readsCommandDuration(text: String, seconds: Int) throws {
    #expect(try CommandDuration.parsePause(text) == .seconds(seconds))
    #expect(try CommandDuration.parseCooldown(text) == seconds)
}

@Test func foreverPauseAndDisabledCooldown() throws {
    #expect(try CommandDuration.parsePause("  FoREVer\n") == .forever)
    for text in [" Off ", " 0\t", "0m0s"] {
        #expect(try CommandDuration.parseCooldown(text) == 0)
    }
    #expect(throws: CommandDuration.ValidationError.invalidFormat) { try CommandDuration.parsePause("off") }
    #expect(throws: CommandDuration.ValidationError.invalidFormat) { try CommandDuration.parsePause("0") }
    #expect(throws: CommandDuration.ValidationError.zeroPause) { try CommandDuration.parsePause("0m0s") }
    #expect(throws: CommandDuration.ValidationError.invalidFormat) { try CommandDuration.parseCooldown("forever") }
}

@Test func checksExactDurationLimits() throws {
    #expect(try CommandDuration.parsePause("36500d") == .seconds(3_153_600_000))
    #expect(throws: CommandDuration.ValidationError.pauseTooLong) { try CommandDuration.parsePause("36500d1s") }
    #expect(try CommandDuration.parseCooldown("6d23h59m60s") == 604_800)
    #expect(throws: CommandDuration.ValidationError.cooldownTooLong) { try CommandDuration.parseCooldown("1w1s") }
}

@Test(arguments: ["", "  ", "42", "m", "1y", "1.5h", "-1h", "+1h", "1 h", "1h 30", "1hr", "1h,2m", "1m leftover"])
func rejectsMalformedCommandDuration(text: String) {
    #expect(throws: CommandDuration.ValidationError.invalidFormat) { try CommandDuration.parsePause(text) }
    #expect(throws: CommandDuration.ValidationError.invalidFormat) { try CommandDuration.parseCooldown(text) }
}

@Test(arguments: [String(repeating: "9", count: 200) + "s", "\(Int.max)w", "1s\(Int.max)s"])
func rejectsOverflowingCommandDuration(text: String) {
    #expect(throws: CommandDuration.ValidationError.pauseTooLong) { try CommandDuration.parsePause(text) }
    #expect(throws: CommandDuration.ValidationError.cooldownTooLong) { try CommandDuration.parseCooldown(text) }
}
