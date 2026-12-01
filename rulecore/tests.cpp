#include "rules.hpp"

#include <array>
#include <cstdint>
#include <iostream>
#include <random>
#include <vector>

namespace {

std::uint32_t pack_action(std::int8_t dx, std::int8_t dy, bool dash) {
    const auto ux = static_cast<std::uint32_t>(static_cast<std::uint8_t>(dx));
    const auto uy = static_cast<std::uint32_t>(static_cast<std::uint8_t>(dy)) << 8;
    const auto d = dash ? (1U << 16) : 0U;
    return ux | uy | d;
}

bool test_card_v1() {
    const std::array<std::uint32_t, 6> win_actions{2, 2, 2, 2, 2, 2};
    const auto win = miniverse::replay("card-v1", 123, win_actions);
    if (!win.valid || win.score != 36 || win.hash != 8660768014306689972ULL || !win.finished || !win.victory) {
        std::cerr << "card-v1 golden mismatch\n";
        return false;
    }

    const std::array<std::uint32_t, 1> illegal{9};
    const auto bad = miniverse::replay("card-v1", 123, illegal);
    if (bad.valid || bad.error != "illegal_action") {
        std::cerr << "card-v1 illegal action mismatch\n";
        return false;
    }
    return true;
}

bool test_arena_v1_determinism_and_anticheat() {
    // 2 players, 12 ticks mirroring Go TestArenaStateDeterministicSpeedClampAndDash (after clamping).
    std::vector<std::uint32_t> actions;
    actions.push_back(2); // playerCount = 2
    for (int tick = 0; tick < 12; ++tick) {
        if (tick == 0) {
            actions.push_back(pack_action(10, -10, false));
        } else if (tick == 1) {
            actions.push_back(pack_action(25, 0, true));
        } else if (tick == 2) {
            actions.push_back(pack_action(10, 0, false));
        } else {
            actions.push_back(pack_action(0, 0, false));
        }
        actions.push_back(pack_action(0, 0, false));
    }

    const auto r1 = miniverse::replay("arena-v1", 12345, actions);
    const auto r2 = miniverse::replay("arena-v1", 12345, actions);
    if (!r1.valid || !r1.finished || r1.hash != r2.hash || r1.hash != 3442991113727572787ULL) {
        std::cerr << "arena-v1 golden mismatch: valid=" << r1.valid << " hash=" << r1.hash << "\n";
        return false;
    }

    // Speed hack dx=50 without dash must be caught.
    const std::vector<std::uint32_t> speed_hack = {1, pack_action(50, 0, false)};
    const auto cheat_res = miniverse::replay("arena-v1", 12345, speed_hack);
    if (cheat_res.valid || cheat_res.error != "speed_limit_exceeded") {
        std::cerr << "arena-v1 failed to reject speed hack\n";
        return false;
    }

    // Back-to-back dash inside 20-tick cooldown must be rejected.
    const std::vector<std::uint32_t> dash_spam = {
        1,
        pack_action(20, 0, true),
        pack_action(20, 0, true),
    };
    const auto dash_res = miniverse::replay("arena-v1", 12345, dash_spam);
    if (dash_res.valid || dash_res.error != "dash_cooldown_violation") {
        std::cerr << "arena-v1 failed to reject dash cooldown violation\n";
        return false;
    }
    return true;
}

bool test_fuzz_20k() {
    std::mt19937 rng(20261201);
    for (int i = 0; i < 20000; ++i) {
        const std::uint32_t seed = rng();
        const std::size_t n = rng() % 48;
        std::vector<std::uint32_t> actions(n);
        for (auto& a : actions) {
            a = rng();
        }
        const std::uint32_t mode = rng() % 3;
        const std::string ver = mode == 0 ? "card-v1" : (mode == 1 ? "arena-v1" : "unknown-v0");
        const auto res = miniverse::replay(ver, seed, actions);
        if (!res.valid && res.score != 0) {
            std::cerr << "fuzz invariant broken: invalid result had non-zero score\n";
            return false;
        }
        if (ver == "unknown-v0" && res.valid) {
            std::cerr << "fuzz invariant broken: unknown version passed\n";
            return false;
        }
    }
    return true;
}

} // namespace

int main() {
    if (!test_card_v1()) {
        return 1;
    }
    if (!test_arena_v1_determinism_and_anticheat()) {
        return 2;
    }
    if (!test_fuzz_20k()) {
        return 3;
    }
    std::cout << "card-v1 + arena-v1 golden tests & 20000 fuzz iterations passed\n";
    return 0;
}
