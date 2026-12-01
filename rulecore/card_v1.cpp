#include "card_v1.hpp"

#include <algorithm>

namespace miniverse {

ReplayResult replay_card_v1(std::uint32_t seed, std::span<const std::uint32_t> actions) {
    ReplayResult r;
    auto fail = [&](const char* error) {
        r.valid = false;
        r.error = error;
        r.score = 0;
        return r;
    };

    if (seed == 0 || actions.empty() || actions.size() > 128) {
        return fail("invalid_replay_bounds");
    }

    std::int32_t hp = 20;
    std::int32_t enemy = 30;
    std::uint32_t rng = seed;
    std::int64_t damage = 0;

    fnv1a_hash32(r.hash, seed);

    for (const auto action : actions) {
        if (r.finished) {
            return fail("action_after_terminal");
        }
        if (action > 2) {
            return fail("illegal_action");
        }

        const auto dealt = action == 0
            ? 0
            : static_cast<std::int32_t>(xorshift32(rng) % 6 + action * 2);
        const auto actual = std::min(dealt, enemy);
        enemy -= actual;
        damage += actual;

        if (enemy > 0) {
            const auto attack = static_cast<std::int32_t>(xorshift32(rng) % 4 + 1);
            hp -= (action == 0) ? (attack / 2) : attack;
        }

        r.finished = (enemy <= 0) || (hp <= 0);
        r.victory = (enemy <= 0) && (hp > 0);

        fnv1a_hash32(r.hash, action);
        fnv1a_hash32(r.hash, static_cast<std::uint32_t>(hp));
        fnv1a_hash32(r.hash, static_cast<std::uint32_t>(enemy));
        fnv1a_hash32(r.hash, rng);
    }

    r.score = damage + (r.victory ? hp : 0);
    return r;
}

} // namespace miniverse
