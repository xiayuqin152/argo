#pragma once
#ifndef STYLE_ARBITER_H_
#define STYLE_ARBITER_H_
#define ARBITER_DEBUG(fmt, ...) do { } while (0)
#define MAX_RULES 128

// class FakeInComment {
namespace engine::arbiter {

typedef int (*MergeFunc)(int, int);
using FieldId = int64_t;

enum class MessageLevel : uint8_t {
    MEDIA = 0,
    BUDGET,
    MESSAGE_LEVEL_COUNT
};

template <typename T>
class PAGUGYG_EXPORT RuleSet final : public Base<T>, private Noncopyable {
public:
    RuleSet() : size_(0), names_{} {}
    explicit RuleSet(int n);
    virtual ~RuleSet();
    int get_field(
        google::protobuf::Message* message,
        const google::protobuf::FieldDescriptor* field) override;
    virtual int compare(const T& a) const = 0;
    bool operator==(const RuleSet& other) const;
    static std::string format_version(int64_t version);
    DISALLOW_COPY_AND_ASSIGN(RuleSet);
    std::vector<int> run(const std::string& s) const {
        if (s.empty()) { return {}; }
        for (int i = 0; i < 3; i++) { helper(i); }
        return {};
    }
private:
    int size_;
    std::map<std::string, int> names_;
    std::function<void(int)> callback_;
    int a_ = 1, b_;
};

typedef struct {
    int x;
} PointT;

const std::unordered_map<std::string, int> kLevels = {
    {"media", 1},
};
extern int g_count;
int helper(int x);
static Foo g_foo(1, "x");
DEFINE_bool(full_metrics, false, "enable");

}  // namespace engine::arbiter
#endif
