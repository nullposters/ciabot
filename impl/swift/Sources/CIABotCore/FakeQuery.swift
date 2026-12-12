package enum FakeQuery {
    /// Makes a fresh copy of a tracking query, including its leading question mark.
    package static func apply(to query: String) -> String {
        var generator = SystemRandomNumberGenerator()
        return apply(to: query) { Int.random(in: 0 ..< $0, using: &generator) }
    }

    /// The draw must return an integer in `0 ..< upperBound` for each eligible scalar.
    package static func apply(
        to query: String, draw: (_ upperBound: Int) throws -> Int
    ) rethrows -> String {
        var output = ""
        var inValue = false
        var escapeRemaining = 0

        for var scalar in query.unicodeScalars {
            switch scalar {
            case "&":
                inValue = false
                escapeRemaining = 0
            case "=" where !inValue:
                inValue = true
            case _ where !inValue:
                break
            case _ where escapeRemaining > 0:
                escapeRemaining -= 1
            case "%":
                escapeRemaining = 2
            case "a" ... "z":
                scalar = Unicode.Scalar(UInt8(ascii: "a") + UInt8(try draw(26)))
            case "A" ... "Z":
                scalar = Unicode.Scalar(UInt8(ascii: "A") + UInt8(try draw(26)))
            case "0" ... "9":
                scalar = Unicode.Scalar(UInt8(ascii: "0") + UInt8(try draw(10)))
            default:
                break
            }
            output.unicodeScalars.append(scalar)
        }
        return output
    }
}
