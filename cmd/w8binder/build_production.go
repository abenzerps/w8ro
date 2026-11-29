//go:build !channeltest

package main

func artifactBuildArguments(_ binderConfig, args []string) ([]string, error) { return args, nil }
