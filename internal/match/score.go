package match

import (
	"context"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const defaultAnthropicModel = anthropic.ModelClaudeSonnet5_5
const defaultAnthropicMaxTokens = 16000
const defaultAnthropicEffort = anthropic.OutputConfigEffortLow

type anthropicConfig struct {
	maxTokens int64
	model     string
	effort    anthropic.OutputConfigEffort
}

type anthropicClient struct {
	client *anthropic.Client
	config anthropicConfig
}

func newAnthropicConfig(maxTokens int64, model string, effort anthropic.OutputConfigEffort) anthropicConfig {
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	if model == "" {
		model = defaultAnthropicModel
	}
	if effort == "" {
		effort = defaultAnthropicEffort
	}
	return anthropicConfig{
		maxTokens: maxTokens,
		model:     model,
		effort:    effort,
	}
}

func newAnthropicClient(config anthropicConfig) *anthropicClient {
	client := anthropic.NewClient()
	return &anthropicClient{
		client: &client,
		config: config,
	}
}

func (c *anthropicClient) sendMessage(ctx context.Context, jobText string) (*anthropic.Message, error) {
	messageParams := anthropic.MessageNewParams{
		Model:     c.config.model,
		MaxTokens: c.config.maxTokens,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(jobText)),
		},
		System: []anthropic.TextBlockParam{{
			Text:         systemPrompt,                              // the same bytes on every call
			CacheControl: anthropic.NewCacheControlEphemeralParam(), // the mark
		}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: c.config.effort,
		},
	}
	return c.client.Messages.New(ctx, messageParams)
}

const systemPrompt = `
You are a helpful assistant that scores job description according to the user's experience and skills.
The user's profile: (private, removed from history)
You will be given a job description and you should score it from 0 to 10,
where 0 means the job is not relevant at all to the user's experience and skills,
and 10 means the job is highly relevant.
Please score in the following criteria:
1. job responsibilities: how well the job responsibilities match the user's experience and skills.
2. required qualifications: how well the required qualifications match the user's experience and skills.
3. preferred qualifications: how well the preferred qualifications match the user's experience and skills.
4. overall relevance: how relevant is the job to the user's experience and skills.
5. location and remote work: how well the job location and remote work options match the user's preferences.
Please provide evidence as well for your score,
explaining which parts of the job description match the user's experience and skills, and which parts do not.
`

var sampleJobText string = `
	System Engineer (Token Factory) 
	location: Austin, Texas, United States; Remote; Remote - Europe
	Responsibilities:

	Develop and optimize low-level kernels and runtime components for AI inference 
	Improve performance of inference engines GPU platforms 
	Profile and debug system-level and hardware-level performance issues 
	Integrate support for new hardware architectures (Hopper, Blackwell, Rubin) 
	Collaborate with ML and backend teams to optimize end-to-end execution 
	

	Required Qualifications:

	Strong proficiency in C++, OR expertise in GPU programming with a focus on low-level high-performance coding and memory management 
	Experience in GPU programming or systems-level software development, e.g. operating system internals, kernel modules, or device drivers 
	Hands-on experience with profiling and debugging tools to identify performance issues on both CPUs and GPUs, and the ability to optimize code based on those findings. 
	Solid understanding of CPU/GPU architecture and memory hierarchy 
	

	Preferred Qualifications: 

	Experience with GPU computing programming: CUDA, ROCm, CUTLASS, Cute, ThunderKittens, Triton, Pallas, Mosaic GPU 
	Familiarity with ML inference runtimes (e.g. TensorRT, TVM) 
	Knowledge of Linux internals, drivers, or compiler toolchains 
	Experience with tools like perf, VTune, Nsight, or ROCm profiler 
	Familiarity with popular inference engines (e.g. such as vLLM, sglang, TGI) 
	

	We conduct coding interviews as part of the process.

	Benefits & Perks:

	Competitive compensation
	Career growth and learning opportunities
	Flexibility and ownership
	Collaborative and innovative culture
	Opportunity to work on impactful AI projects
	International environment and talented teams
	What's it like to work at Nebius:

	Fast moving - Bold thinking - Constant growth - Meaningful impact - Trust and real ownership - Opportunity to shape the future of AI 
`
