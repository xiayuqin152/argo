import Foundation

/// Maps a failed page load to the one Chinese sentence the browser pane shows
/// and the Agent receives (OR-016). Pure: WebKit errors arrive as a domain and
/// a numeric code, so LoomKit needs no WebKit import and its tests run on Linux.
///
/// Two error kinds are not failures of the page the user asked for and must
/// never be reported:
/// - `NSURLErrorCancelled` (-999): the load was superseded or stopped.
/// - `WebKitErrorFrameLoadInterruptedByPolicyChange` (102): a download started.
public enum BrowserLoadError {
    public static let cancelledCode = -999
    public static let policyChangeCode = 102
    public static let nsURLDomain = "NSURLErrorDomain"
    public static let cfNetworkDomain = "kCFErrorDomainCFNetwork"
    public static let webKitDomain = "WebKitErrorDomain"
    public static let wkErrorDomain = "WKErrorDomain"

    /// nil when the error is not a page-load failure (cancel, download, a
    /// plug-in taking the load); otherwise one short Chinese sentence.
    public static func message(domain: String, code: Int, url: URL?) -> String? {
        if code == cancelledCode { return nil }
        if domain == webKitDomain {
            switch code {
            case policyChangeCode, 204: // 204: a plug-in will handle the load
                return nil
            case 100:
                return "\(trailing(url))内容类型无法显示"
            case 101:
                return "打不开\(leading(url))"
            case 103:
                return "浏览器不允许访问\(spaced(url))的端口"
            default:
                break
            }
        }
        if domain == wkErrorDomain {
            switch code {
            case 102:
                return "页面渲染进程意外退出，请重试"
            case 103:
                return "网页视图已失效，请重新打开"
            default:
                break
            }
        }
        if domain == nsURLDomain || domain == cfNetworkDomain {
            switch code {
            case -1000, -1002:
                return "网址无效"
            case -1001:
                return hostPort(url).map { "连接 \($0) 超时" } ?? "连接这个网页超时"
            case -1003, -1006:
                return host(url).map { "找不到主机 \($0)" } ?? "找不到这个网站"
            case -1004:
                return "连不上\(leading(url))"
            case -1005:
                return "与\(spaced(url))的连接中断了"
            case -1007:
                return "\(trailing(url))重定向次数太多"
            case -1009:
                return "没有网络，打不开\(leading(url))"
            case -1011, -1015:
                return "\(trailing(url))返回了异常内容"
            case -1014:
                return "\(trailing(url))没有返回内容"
            case -1022:
                return "\(trailing(url))要求使用 HTTPS"
            case -1100:
                return "找不到文件"
            case -1103...(-1101):
                return "无法读取文件"
            case -1206...(-1200):
                return host(url).map { "\($0) 的证书不受信任" } ?? "这个网站的证书不受信任"
            default:
                return "打不开\(leading(url))（错误码 \(code)）"
            }
        }
        return "打不开\(leading(url))（错误码 \(code)）"
    }

    /// "localhost:5173" when a port was named, else the host, else nil.
    static func hostPort(_ url: URL?) -> String? {
        guard let host = url?.host, !host.isEmpty else { return nil }
        if let port = url?.port { return "\(host):\(port)" }
        return host
    }

    static func host(_ url: URL?) -> String? {
        guard let host = url?.host, !host.isEmpty else { return nil }
        return host
    }

    /// " localhost:5173" (leading space for Latin text) or "这个网页".
    static func leading(_ url: URL?) -> String {
        hostPort(url).map { " " + $0 } ?? "这个网页"
    }

    /// "localhost:5173 " (trailing space) or "这个网页".
    static func trailing(_ url: URL?) -> String {
        hostPort(url).map { $0 + " " } ?? "这个网页"
    }

    /// " localhost:5173 " (both spaces) or "这个网页".
    static func spaced(_ url: URL?) -> String {
        hostPort(url).map { " \($0) " } ?? "这个网页"
    }
}
