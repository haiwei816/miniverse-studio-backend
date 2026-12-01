#pragma once

#include <cstdint>
#include <span>
#include <string>

#include "arena_v1.hpp"
#include "card_v1.hpp"
#include "rng.hpp"

namespace miniverse {

using Result = ReplayResult;

inline ReplayResult replay(const std::string& version, std::uint32_t seed, std::span<const std::uint32_t> actions) {
    if (version == "card-v1") {
        return replay_card_v1(seed, actions);
    }
    if (version == "arena-v1") {
        return replay_arena_v1(seed, actions);
    }
    ReplayResult r;
    r.valid = false;
    r.error = "unsupported_version";
    r.score = 0;
    return r;
}

} // namespace miniverse
