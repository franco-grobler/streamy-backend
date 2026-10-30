# Gemini Testing Standards

This document outlines the testing standards that must be adhered to for all code created or modified by Gemini.

## 1. Test-Driven Development (TDD)

All new functionality must be accompanied by a comprehensive suite of tests. Tests should be written before the implementation code where possible, following a Test-Driven Development (TDD) approach.

## 2. Coverage Requirements

All new and modified code must have 100% test coverage for:

- **Statements:** Every statement in the code must be executed by at least one test.
- **Branches:** Every possible branch of a conditional statement (e.g., `if`, `switch`) must be tested.
- **Functions:** Every function must be called by at least one test.

## 3. Test Case Specifications

Tests must cover the following cases:

- **Happy Path:** Test the expected, normal behavior of the code.
- **Edge Cases:** Test the boundaries and limits of the code. This includes, but is not limited to:
    - Null or empty inputs
    - Zero values
    - Maximum and minimum values
    - Unexpected or invalid input types
- **Error Conditions:** Test how the code handles errors and failures. This includes, but is not limited to:
    - I/O errors
    - Network errors
    - Invalid or malformed data

## 4. Test Quality

- **Assertions:** Tests must include specific and meaningful assertions to verify the behavior of the code.
- **Isolation:** Tests should be isolated from each other. The outcome of one test should not affect the outcome of another.
- **Readability:** Tests should be clear, concise, and easy to understand.

## 5. Benchmark Tests

For performance-critical code, benchmark tests must be written to measure the performance of the implementation and to prevent performance regressions. Benchmarks should be written for different scenarios and input sizes to provide a comprehensive understanding of the code's performance characteristics.