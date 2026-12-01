#pragma once

#include <cstdint>
#include <span>
#include <string>

#include "rng.hpp"

namespace miniverse {

inline constexpr std::int32_t kArenaSize = 1000;
inline constexpr std::int32_t kNormalMaxStep = 10;
inline constexpr std::int32_t kDashMaxStep = 25;
inline constexpr int kDashCooldownTick = 20;
inline constexpr std::int32_t kPickupRadiusSq = 30 * 30;
inline constexpr std::size_t kMaxActiveOrbs = 5;
inline constexpr std::size_t kMaxArenaTicks = 2400;

ReplayResult replay_arena_v1(std::uint32_t seed, std::span<const std::uint32_t> actions);

} // namespace miniverse
