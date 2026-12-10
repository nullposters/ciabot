import Foundation

enum MessageURL {
    static func containsURL(in text: String) -> Bool {
        text.range(
            of: #"(?<![A-Za-z0-9_])[Hh][Tt][Tt][Pp][Ss]?://\S"#,
            options: .regularExpression
        ) != nil
    }
}
