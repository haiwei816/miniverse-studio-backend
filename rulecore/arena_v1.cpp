#include "arena_v1.hpp"

#include <algorithm>
#include <array>
#include <cstddef>
#include <vector>

namespace miniverse {
namespace {

struct ArenaPlayer {
    std::int32_t x = 0;
    std::int32_t y = 0;
    std::int64_t score = 0;
    int dash_ready_tick = 0;
};

struct ArenaOrb {
    std::int32_t x = 0;
    std::int32_t y = 0;
    std::int32_t value = 0;
};

void spawn_orb_if_needed(int tick, std::uint32_t& rng, std::vector<ArenaOrb>& orbs) {
    if (tick % 10 != 0 || orbs.size() >= kMaxActiveOrbs) {
        return;
    }
    const auto ox = static_cast<std::int32_t>(50 + xorshift32(rng) % 901);
    const auto oy = static_cast<std::int32_t>(50 + xorshift32(rng) % 901);
    const auto oval = static_cast<std::int32_t>(10 + (xorshift32(rng) % 3) * 5);
    orbs.push_back(ArenaOrb{ox, oy, oval});
}

void resolve_orb_pickups(std::vector<ArenaPlayer>& players, std::vector<ArenaOrb>& orbs) {
    for (auto& p : players) {
        for (std::size_t j = 0; j < orbs.size();) {
            const std::int32_t dx = p.x - orbs[j].x;
            const std::int32_t dy = p.y - orbs[j].y;
            if (dx * dx + dy * dy <= kPickupRadiusSq) {
                p.score += orbs[j].value;
                orbs.erase(orbs.begin() + static_cast<std::ptrdiff_t>(j));
                continue;
            }
            ++j;
        }
    }
}

} // namespace

ReplayResult replay_arena_v1(std::uint32_t seed, std::span<const std::uint32_t> actions) {
    ReplayResult r;
    auto fail = [&](const char* error) {
        r.valid = false;
        r.error = error;
        r.score = 0;
        return r;
    };

    if (seed == 0 || actions.empty()) {
        return fail("invalid_replay_bounds");
    }

    const std::uint32_t player_count = actions[0];
    if (player_count < 1 || player_count > 4) {
        return fail("invalid_player_count");
    }

    const std::size_t payload_len = actions.size() - 1;
    if (payload_len == 0 || payload_len % player_count != 0) {
        return fail("invalid_action_alignment");
    }

    const std::size_t tick_count = payload_len / player_count;
    if (tick_count > kMaxArenaTicks) {
        return fail("invalid_replay_bounds");
    }

    constexpr std::array<std::array<std::int32_t, 2>, 4> kSpawns = {{
        {{150, 150}},
        {{850, 850}},
        {{150, 850}},
        {{850, 150}},
    }};

    std::vector<ArenaPlayer> players(player_count);
    for (std::uint32_t i = 0; i < player_count; ++i) {
        const auto& sp = kSpawns[i % kSpawns.size()];
        players[i].x = sp[0];
        players[i].y = sp[1];
    }

    std::uint32_t rng = seed;
    std::vector<ArenaOrb> orbs;
    orbs.reserve(kMaxActiveOrbs);

    fnv1a_hash32(r.hash, seed);
    fnv1a_hash32(r.hash, player_count);

    for (std::size_t tick = 0; tick < tick_count; ++tick) {
        spawn_orb_if_needed(static_cast<int>(tick), rng, orbs);

        for (std::uint32_t i = 0; i < player_count; ++i) {
            const std::uint32_t packed = actions[1 + tick * player_count + i];
            if ((packed & ~0x1ffffU) != 0) {
                return fail("illegal_action");
            }
            const auto dx = static_cast<std::int32_t>(static_cast<std::int8_t>(packed & 0xffU));
            const auto dy = static_cast<std::int32_t>(static_cast<std::int8_t>((packed >> 8) & 0xffU));
            const bool dash = (packed & (1U << 16)) != 0;

            std::int32_t limit = kNormalMaxStep;
            if (dash) {
                if (static_cast<int>(tick) < players[i].dash_ready_tick) {
                    return fail("dash_cooldown_violation");
                }
                limit = kDashMaxStep;
                players[i].dash_ready_tick = static_cast<int>(tick) + kDashCooldownTick;
            }
            if (dx < -limit || dx > limit || dy < -limit || dy > limit) {
                return fail("speed_limit_exceeded");
            }
            players[i].x = std::clamp(players[i].x + dx, 0, kArenaSize);
            players[i].y = std::clamp(players[i].y + dy, 0, kArenaSize);
        }

        resolve_orb_pickups(players, orbs);

        for (const auto& p : players) {
            fnv1a_hash32(r.hash, static_cast<std::uint32_t>(p.x));
            fnv1a_hash32(r.hash, static_cast<std::uint32_t>(p.y));
            fnv1a_hash32(r.hash, static_cast<std::uint32_t>(p.score));
        }
        fnv1a_hash32(r.hash, rng);
    }

    std::int64_t best_score = 0;
    for (const auto& p : players) {
        best_score = std::max(best_score, p.score);
    }
    r.score = best_score;
    r.finished = true;
    r.victory = best_score > 0;
    return r;
}

} // namespace miniverse
