import Foundation

/// The page's way of writing a time (web/js/time-text.js, FT44-02), for the
/// shell's own rows: today 「14:02」, yesterday 「昨天 14:02」, this year
/// 「11 月 4 日 14:02」, an earlier year 「2025-12-01」. Days are cut in the
/// Mac's zone, which is the page's zone unless Settings pins another.
public enum WhenText {
    /// A question waiting longer than this is 「隔夜」 (FT44-01).
    public static let overnightSeconds: TimeInterval = 8 * 3600

    /// loomd writes RFC 3339 with up to nine fractional digits; the fraction
    /// does not change a minute-level text, so it is dropped before parsing.
    public static func parse(_ text: String?) -> Date? {
        guard let text, !text.isEmpty else { return nil }
        let plain = text.replacingOccurrences(of: #"\.\d+"#, with: "", options: .regularExpression)
        return ISO8601DateFormatter().date(from: plain)
    }

    public static func when(_ at: Date, now: Date, timeZone: TimeZone = .current) -> String {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = timeZone
        let t = cal.dateComponents([.year, .month, .day, .hour, .minute], from: at)
        let n = cal.dateComponents([.year], from: now)
        let clock = String(format: "%02d:%02d", t.hour ?? 0, t.minute ?? 0)
        let days = cal.dateComponents([.day], from: cal.startOfDay(for: now), to: cal.startOfDay(for: at)).day ?? 0
        switch days {
        case 0: return clock
        case -1: return "昨天 \(clock)"
        case 1: return "明天 \(clock)"
        default:
            if t.year == n.year { return "\(t.month ?? 0) 月 \(t.day ?? 0) 日 \(clock)" }
            return String(format: "%04d-%02d-%02d", t.year ?? 0, t.month ?? 0, t.day ?? 0)
        }
    }

    /// A length of time in its largest whole unit.
    public static func span(_ seconds: TimeInterval) -> String {
        let minutes = Int(max(0, seconds) / 60)
        if minutes < 1 { return "不到 1 分钟" }
        if minutes < 60 { return "\(minutes) 分钟" }
        let hours = minutes / 60
        if hours < 24 { return "\(hours) 小时" }
        return "\(hours / 24) 天"
    }

    /// 「等了 14 小时（昨天 19:10）」, with 「隔夜 · 」 in front after eight hours.
    public static func wait(_ at: Date, now: Date, timeZone: TimeZone = .current) -> String {
        let waited = now.timeIntervalSince(at)
        let text = "等了 \(span(waited))（\(when(at, now: now, timeZone: timeZone))）"
        return overnight(at, now: now) ? "隔夜 · \(text)" : text
    }

    public static func overnight(_ at: Date, now: Date) -> Bool {
        now.timeIntervalSince(at) > overnightSeconds
    }
}
