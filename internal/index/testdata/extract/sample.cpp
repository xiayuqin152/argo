#include "a.h"
namespace engine {
namespace arbiter {

const char* s = "void fake_in_string() {";
auto raw = R"json({"a": "int fake_raw() {"})json";
int big = 1'000'000;

std::shared_ptr<::idl::Ctx> RuleSet::MakeCtx(
    const std::string& name,
    int level) {
    return nullptr;
}

RuleSet::~RuleSet() {
}

int ns2::Outer<int>::Inner::compute(int x) const noexcept {
    return x;
}

#if 0
void disabled_function() {
#endif

#ifdef USE_NEW
static int choose(int a) {
#else
static int choose(int a, int b) {
#endif
    return a;
}

TEST_F(RuleSetTest, Basic) {
    EXPECT_TRUE(true);
}

int main(int argc, char** argv) { return 0; }

}  // namespace arbiter
}  // namespace engine
