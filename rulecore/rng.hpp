#pragma once

#include <cstdint>
#include <string>

namespace miniverse {

inline constexpr std::uint64_t kFnvOffsetBasis = 14695981039346656037ULL;
inline constexpr std::uint64_t kFnvPrime = 1099511628211ULL;

struct ReplayResult {
    bool valid = true;
    std::int64_t score = 0;
    std::uint64_t hash = kFnvOffsetBasis;
    std::string error;
    bool finished = false;
    bool victory = false;
};

inline std::uint32_t xorshift32(std::uint32_t& state) {
    if (state == 0) {
        state = 2463534242U;
    }
    state ^= state << 13;
    state ^= state >> 17;
    state ^= state << 5;
    return state;
}

inline void fnv1a_hash32(std::uint64_t& h, std::uint32_t v) {
    for (int i = 0; i < 4; ++i) {
        h ^= static_cast<std::uint64_t>((v >> (i * 8)) & 0xffU);
        h *= kFnvPrime;
    }
}

} // namespace miniverse
