find_package(GTest REQUIRED)
include(GoogleTest)

add_executable(vaultdb-tests
    test_json_utils.cpp
    test_string_utils.cpp
)
target_link_libraries(vaultdb-tests PRIVATE GTest::gtest_main vaultdb)
gtest_discover_tests(vaultdb-tests)
