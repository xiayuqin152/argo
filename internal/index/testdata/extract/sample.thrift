include "base.thrift"
namespace go ad.adstatus

typedef i64 AdId
typedef map<string, list<i64>> IdMap
const i32 MAX_COUNT = 100
const map<string, string> DEFAULT_TAGS = {"a": "b"}

# struct FakeInComment {
enum Status {
  UNKNOWN = 0;
  PLATFORM = 1, // comment
  STATUS_SIZE;
}

struct StatusInfo {
    1: Status status,
    2: optional i64 latest_update_time, // 最近一次更新时间
    3: required map<string, list<i64>> extra = {},
    4: base.Base Base (go.tag = "json:\"base\""),
    255: optional base.BaseResp BaseResp,
}

exception AdError {
  1: string message
}

service AdStatusService {
    AdStatusResponse GetAdStatus(1: AdStatusRequest req),
    oneway void Ping(),
    map<string, list<i64>> BatchGet(1: list<i64> ids) throws (1: AdError e);
}
