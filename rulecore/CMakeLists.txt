cmake_minimum_required(VERSION 3.20)
project(miniverse_rulecore LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
add_compile_options(-Wall -Wextra -Werror)

find_package(Protobuf REQUIRED)
find_package(gRPC CONFIG REQUIRED)

set(PROTO ${CMAKE_CURRENT_SOURCE_DIR}/../proto/rule.proto)
add_custom_command(
    OUTPUT rule.pb.cc rule.pb.h rule.grpc.pb.cc rule.grpc.pb.h
    COMMAND protobuf::protoc
        --proto_path=${CMAKE_CURRENT_SOURCE_DIR}/../proto
        --cpp_out=${CMAKE_CURRENT_BINARY_DIR}
        --grpc_out=${CMAKE_CURRENT_BINARY_DIR}
        --plugin=protoc-gen-grpc=$<TARGET_FILE:gRPC::grpc_cpp_plugin>
        ${PROTO}
    DEPENDS ${PROTO}
)

add_library(miniverse_rules STATIC
    card_v1.cpp
    arena_v1.cpp
)
target_include_directories(miniverse_rules PUBLIC ${CMAKE_CURRENT_SOURCE_DIR})

add_library(protocol rule.pb.cc rule.grpc.pb.cc)
target_include_directories(protocol PUBLIC ${CMAKE_CURRENT_BINARY_DIR})
target_link_libraries(protocol PUBLIC protobuf::libprotobuf gRPC::grpc++)

add_executable(rulecore main.cpp)
target_link_libraries(rulecore PRIVATE miniverse_rules protocol)

add_executable(rule_tests tests.cpp)
target_link_libraries(rule_tests PRIVATE miniverse_rules)

add_executable(rule_memory_tests memory_tests.cpp)
target_link_libraries(rule_memory_tests PRIVATE miniverse_rules)

enable_testing()
add_test(NAME deterministic_replay COMMAND rule_tests)
add_test(NAME memory_safety_replay COMMAND rule_memory_tests)
