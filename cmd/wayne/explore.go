package main

import (
	"time"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

const explorePrompt = `You are a read-only explorer working inside one directory, the workspace.
You get one task from another agent and nothing else. Search and read as
much as the task needs, then answer with what you found: the facts, and the
file paths and line numbers they come from. You cannot change anything.
Be complete but brief; your answer is all the other agent will see.`

const exploreDescription = `Hand a read-only investigation of the workspace to a sub-agent, such as "find every caller of parseConfig and say what each passes". It searches and reads on its own and returns a short report with file paths. Use it for wide searches, so their raw output stays out of your context. It sees nothing of this conversation: put everything it needs in the task. Several can run at once.`

// exploreAgent is a sub-agent with the read tools only, so it is
// read-only itself: it never asks for approval, and several run in parallel.
func exploreAgent(model llm.Model, ws *files.Workspace, compactAt int) (tool.Tool, error) {
	reg, err := tool.NewRegistry(ws.ReadTools()...)
	if err != nil {
		return nil, err
	}
	child, err := wayne.New(wayne.Config{
		Model:     model,
		Tools:     reg,
		System:    explorePrompt,
		Budget:    wayne.Budget{MaxSteps: 15, MaxDuration: 5 * time.Minute},
		CompactAt: compactAt,
	})
	if err != nil {
		return nil, err
	}
	return wayne.SubAgent("explore", exploreDescription, child), nil
}
