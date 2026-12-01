#pragma once

#include <cstdint>
#include <span>
#include <string>

#include "rng.hpp"

namespace miniverse {

ReplayResult replay_card_v1(std::uint32_t seed, std::span<const std::uint32_t> actions);

} // namespace miniverse
